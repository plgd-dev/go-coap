package dtls

import (
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/pion/dtls/v3"
	dtlsnet "github.com/pion/dtls/v3/pkg/net"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/internal/packetconn"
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
// cfg accepts a DTLSv4ClientOptions value built with NewDTLSv4ClientOptions
// (recommended, pion/dtls/v4), or the deprecated pion/dtls v3 configurations:
// a *dtls.Config or a DTLSClientOptions value built with NewDTLSClientOptions.
//
// With DTLSv4ClientOptions, Dial verifies the server certificate against the
// host part of target ("localhost" for an empty host), or against the name set
// with DTLSv4ClientOptions.WithServerName; a piondtlsv4.WithServerName among
// the pion options has no effect. DTLSv4ClientOptions.WithoutHostnameVerification
// disables the hostname check and SNI; the chain is still verified unless
// piondtlsv4.WithInsecureSkipVerify(true) is set.
//
// With a *dtls.Config that sets neither ServerName nor InsecureSkipVerify,
// Dial verifies the server certificate against the host part of target
// ("localhost" for an empty host) on a copy of cfg; cfg itself is not
// modified. A VerifyPeerCertificate or
// VerifyConnection callback in a *dtls.Config runs in addition to that check.
//
// With DTLSClientOptions, Dial passes the host part of target as the
// ServerName before the pion options, so a piondtls.WithServerName among them
// replaces it, and an empty piondtls.WithServerName("") turns the hostname
// check off. Dial does not pass the host when hostname verification was
// disabled with DTLSClientOptions.WithoutHostnameVerification, or when a
// callback was set with DTLSClientOptions.WithVerifyPeerCertificate or
// DTLSClientOptions.WithVerifyConnection (the callback then checks the peer
// identity). Dial cannot see a callback passed as a pion option
// (piondtls.WithVerifyPeerCertificate), so it still passes the host then.
//
// For certificates without a matching SAN, such as OCF / iotivity-lite
// device certificates that identify the device by CN "uuid:<device-id>", use
// DTLSv4ClientOptions.WithoutHostnameVerification with
// piondtlsv4.WithVerifyPeerCertificate or piondtlsv4.WithVerifyConnection to
// check the device identity, as without a callback any certificate from the
// configured roots is accepted; with the deprecated v3 options,
// DTLSClientOptions.WithVerifyPeerCertificate or
// DTLSClientOptions.WithVerifyConnection. A certificate whose extended key
// usage does not allow server authentication needs InsecureSkipVerify with a
// callback that verifies the chain and the identity.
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

	if err := clientConfigError(cfg); err != nil {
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

	conn, err := newClientConn(c, cfg, serverName, defaultCfg.MTU)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	// Never append to the caller's variadic slice: it may share its backing array.
	clientOptions := make([]udp.Option, len(opts)+1)
	copy(clientOptions, opts)
	clientOptions[len(opts)] = options.WithCloseSocket()
	return newClient(conn, clientOptions...), nil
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

// clientConfigError returns the error recorded in DTLSClientOptions by a
// method given an invalid argument.
func clientConfigError[T DTLSClientConfig](cfg T) error {
	if v, ok := any(cfg).(DTLSClientOptions); ok {
		return v.err
	}
	return nil
}

// maxReceiveBufferSize is the largest size that piondtlsv4.WithReceiveBufferSize
// takes.
const maxReceiveBufferSize = 65535

// receiveBufferSize returns the size of the buffer that pion/dtls v4 needs for
// a datagram of a peer whose MTU is mtu. It may hold several records, and one
// with mtu bytes of data adds at most a header of 13 bytes, a connection ID of 255
// bytes and, for encryption, 2048 bytes (RFC 6347 section 4.1, RFC 9146 section 4).
func receiveBufferSize(mtu uint16) int {
	return min(int(mtu)+13+255+2048, maxReceiveBufferSize)
}

// defaultReceiveBufferSize is the default of piondtlsv4.WithReceiveBufferSize.
const defaultReceiveBufferSize = 8192

func newClientConn[T DTLSClientConfig](c net.Conn, cfg T, serverName string, mtu uint16) (net.Conn, error) {
	switch v := any(cfg).(type) {
	case DTLSv4ClientOptions:
		// The server name is applied after the caller's options, so a
		// piondtlsv4.WithServerName among them, empty or not, can neither
		// replace it nor turn the hostname check off.
		clientOpts := make([]piondtlsv4.ClientOption, 0, len(v.opts)+2)
		// pion/dtls drops a datagram that does not fit its buffer without an
		// error. A size among the caller's options replaces this one.
		if size := receiveBufferSize(mtu); size > defaultReceiveBufferSize {
			clientOpts = append(clientOpts, piondtlsv4.WithReceiveBufferSize(size))
		}
		clientOpts = append(clientOpts, v.opts...)
		switch {
		case v.skipHostnameVerification:
			clientOpts = append(clientOpts, piondtlsv4.WithServerName(""))
		case v.serverName != "":
			clientOpts = append(clientOpts, piondtlsv4.WithServerName(v.serverName))
		default:
			clientOpts = append(clientOpts, piondtlsv4.WithServerName(serverName))
		}
		return piondtlsv4.Client(packetconn.FromConn(c), c.RemoteAddr(), clientOpts...)
	case *dtls.Config:
		if v != nil && v.ServerName == "" && !v.InsecureSkipVerify {
			withServerName := *v
			withServerName.ServerName = serverName
			v = &withServerName
		}
		return dtls.Client(dtlsnet.PacketConnFromConn(c), c.RemoteAddr(), v) //nolint:staticcheck
	case DTLSClientOptions:
		if v.err != nil {
			return nil, v.err
		}
		clientOpts := make([]dtls.ClientOption, 0, len(v.opts)+1)
		if !v.skipHostnameVerification && !v.hasVerifyCallback() {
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

// Client creates client over a pion/dtls v3 connection.
//
// Deprecated: pion/dtls v3 support will be removed in a future major version;
// use ClientV4 with a pion/dtls/v4 connection.
func Client(conn *dtls.Conn, opts ...udp.Option) *udpClient.Conn {
	return newClient(conn, opts...)
}

// ClientV4 creates client over a pion/dtls/v4 connection.
func ClientV4(conn *piondtlsv4.Conn, opts ...udp.Option) *udpClient.Conn {
	return newClient(conn, opts...)
}

// newClient creates client over a pion/dtls connection of a supported major
// version.
func newClient(conn net.Conn, opts ...udp.Option) *udpClient.Conn {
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
			bw.SetMaxReceiveResponseBodySize(cfg.BlockwiseMaxReceiveResponseBodySize)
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
		// One connection is one DTLS association, which keeps its exchanges
		// when the DTLS layer moves the peer to a new address.
		udpClient.WithAssociationPeerIdentity(),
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
