package dtls

import (
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/pion/dtls/v3"
	dtlsnet "github.com/pion/dtls/v3/pkg/net"
	"github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
)

var DefaultConfig = func() udpClient.Config {
	cfg := udpClient.DefaultConfig
	cfg.Handler = func(w *responsewriter.ResponseWriter[*udpClient.Conn], r *pool.Message) {
		if r.Type() == message.Confirmable && r.Code() >= 64 && r.Code() < 192 {
			w.Message().SetType(message.Reset)
			return
		}
		switch r.Code() {
		case codes.GET, codes.POST, codes.PUT, codes.DELETE, codes.FETCH, codes.PATCH, codes.IPATCH:
			if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
				cfg.Errors(fmt.Errorf("dtls client: cannot set response: %w", err))
			}
		}
	}
	return cfg
}()

// Dial creates a client connection to the given target.
// The host part of target is used as the ServerName, so the server
// certificate is verified against it, unless cfg sets a ServerName,
// sets InsecureSkipVerify, or supplies its own verification callback
// (VerifyPeerCertificate or VerifyConnection). Such a callback must verify
// the peer identity itself; otherwise any certificate that chains to the
// configured roots is accepted. This keeps certificates without a matching
// SAN, such as OCF / iotivity-lite device certificates that identify the
// device by CN "uuid:<device-id>", working. Without a ServerName, no SNI is
// sent. An explicit ServerName is verified unless InsecureSkipVerify is set
// or, with DTLSClientOptions, WithoutHostnameVerification is used.
// A resumed session runs VerifyConnection but not VerifyPeerCertificate, and
// the client session cache is keyed by the remote address and the
// ServerName: with a SessionStore, check the identity in VerifyConnection,
// and give targets that share an address but not an identity their own
// ServerName or SessionStore.
// For a target with an empty host, the server name defaults to "localhost".
// With DTLSClientOptions, register the callback with
// DTLSClientOptions.WithVerifyPeerCertificate or
// DTLSClientOptions.WithVerifyConnection; a callback passed directly as a
// pion option is opaque to Dial, so the hostname is still derived.
// DTLSClientOptions.WithoutHostnameVerification disables the hostname check
// and SNI, while retaining certificate chain verification by default.
// cfg accepts either a *dtls.Config (backward-compatible legacy path) or a
// DTLSClientOptions value built with NewDTLSClientOptions (recommended).
func Dial[T DTLSClientConfig](target string, cfg T, opts ...udp.Option) (*udpClient.Conn, error) {
	defaultCfg := DefaultConfig
	for _, o := range opts {
		o.UDPClientApply(&defaultCfg)
	}
	if _, err := defaultCfg.QBlockwiseConfig.Resolve(); err != nil {
		return nil, err
	}
	if err := blockwise.ValidateQBlockwiseConfig(defaultCfg.QBlockwiseMode, defaultCfg.BlockwiseEnable); err != nil {
		return nil, err
	}

	serverName, err := serverNameFromTarget(target)
	if err != nil {
		return nil, err
	}
	c, err := defaultCfg.Dialer.DialContext(defaultCfg.Ctx, defaultCfg.Net, target)
	if err != nil {
		return nil, err
	}

	conn, err := newClientConn(c, cfg, serverName)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	// Never append to the caller's variadic slice: it may share its backing array.
	clientOptions := make([]udp.Option, len(opts)+1)
	copy(clientOptions, opts)
	clientOptions[len(opts)] = options.WithCloseSocket()
	return Client(conn, clientOptions...), nil
}

func serverNameFromTarget(target string) (string, error) {
	serverName, _, err := net.SplitHostPort(target)
	if err != nil {
		return "", err
	}
	if serverName == "" {
		return "localhost", nil
	}
	addr, parseErr := netip.ParseAddr(serverName)
	if parseErr == nil && addr.Zone() != "" {
		serverName = addr.WithZone("").String()
	}
	return serverName, nil
}

func newClientConn[T DTLSClientConfig](c net.Conn, cfg T, serverName string) (*dtls.Conn, error) {
	switch v := any(cfg).(type) {
	case *dtls.Config:
		if v != nil && v.ServerName == "" && !v.InsecureSkipVerify &&
			v.VerifyPeerCertificate == nil && v.VerifyConnection == nil {
			withServerName := *v
			withServerName.ServerName = serverName
			v = &withServerName
		}
		return dtls.Client(dtlsnet.PacketConnFromConn(c), c.RemoteAddr(), v) //nolint:staticcheck
	case DTLSClientOptions:
		clientOpts := make([]dtls.ClientOption, 0, len(v.opts)+1)
		if !v.skipHostnameVerification && !v.hasVerifyCallback {
			clientOpts = append(clientOpts, dtls.WithServerName(serverName))
		}
		clientOpts = append(clientOpts, v.opts...)
		if v.skipHostnameVerification {
			clientOpts = append(clientOpts, dtls.WithServerName(""))
		}
		return dtls.ClientWithOptions(dtlsnet.PacketConnFromConn(c), c.RemoteAddr(), clientOpts...)
	default:
		panic("unreachable: unexpected type in DTLSClientConfig constraint")
	}
}

// Client creates client over dtls connection.
func Client(conn *dtls.Conn, opts ...udp.Option) *udpClient.Conn {
	cfg := DefaultConfig
	for _, o := range opts {
		o.UDPClientApply(&cfg)
	}
	cfg.QBlockwiseSecure = true
	if cfg.Errors == nil {
		cfg.Errors = func(error) {
			// default no-op
		}
	}
	if _, err := cfg.QBlockwiseConfig.Resolve(); err != nil {
		cfg.Errors(err)
	}
	if err := blockwise.ValidateQBlockwiseConfig(cfg.QBlockwiseMode, cfg.BlockwiseEnable); err != nil {
		cfg.Errors(err)
	}
	if cfg.CreateInactivityMonitor == nil {
		cfg.CreateInactivityMonitor = func() udpClient.InactivityMonitor {
			return inactivity.NewNilMonitor[*udpClient.Conn]()
		}
	}
	if cfg.MessagePool == nil {
		cfg.MessagePool = pool.New(0, 0)
	}
	errorsFunc := cfg.Errors
	cfg.Errors = func(err error) {
		if coapNet.IsCancelOrCloseError(err) {
			// this error was produced by cancellation context or closing connection.
			return
		}
		errorsFunc(fmt.Errorf("dtls: %v: %w", conn.RemoteAddr(), err))
	}

	createBlockWise := func(*udpClient.Conn) *blockwise.BlockWise[*udpClient.Conn] {
		return nil
	}
	if cfg.BlockwiseEnable {
		createBlockWise = func(cc *udpClient.Conn) *blockwise.BlockWise[*udpClient.Conn] {
			v := cc
			bw := blockwise.New(
				v,
				cfg.BlockwiseTransferTimeout,
				cfg.Errors,
				func(token message.Token) (*pool.Message, bool) {
					return v.GetObservationRequest(token)
				},
			)
			bw.SetReceivingMessagesCacheMaxEntries(cfg.BlockwiseReceivingMessagesCacheMaxEntries)
			bw.SetMaxReceiveBodySize(cfg.BlockwiseMaxReceiveBodySize)
			bw.SetRequireBlock2ETag(cfg.BlockwiseRequireBlock2ETag)
			bw.SetSendingMessagesCacheMaxEntries(cfg.BlockwiseSendingMessagesCacheMaxEntries)
			return bw
		}
	}

	monitor := cfg.CreateInactivityMonitor()
	l := coapNet.NewDTLSClientConn(conn, func(err error) {
		errorsFunc(fmt.Errorf("dtls: %v: %w", conn.RemoteAddr(), err))
	})
	l.SetHandshakeTimeout(cfg.HandshakeTimeout)
	session := server.NewSession(cfg.Ctx,
		l,
		cfg.MaxMessageSize,
		cfg.MTU,
		cfg.CloseSocket,
	)
	// Report datagrams the session drops, such as those over the max message size.
	session.SetErrors(errorsFunc)
	cc := udpClient.NewConnWithOpts(session,
		&cfg,
		udpClient.WithBlockWise(createBlockWise),
		udpClient.WithInactivityMonitor(monitor),
		udpClient.WithRequestMonitor(cfg.RequestMonitor),
	)

	cfg.PeriodicRunner(func(now time.Time) bool {
		cc.CheckExpirations(now)
		return cc.Context().Err() == nil
	})

	go func() {
		err := cc.Run()
		if err != nil {
			cfg.Errors(err)
		}
	}()

	return cc
}
