package tcp

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/options"
	client "github.com/plgd-dev/go-coap/v3/tcp/client"
)

// A Option sets options such as credentials, keepalive parameters, etc.
type Option interface {
	TCPClientApply(cfg *client.Config)
}

func createBlockWiseFactory(cfg *client.Config) func(*client.Conn) *blockwise.BlockWise[*client.Conn] {
	if !cfg.BlockwiseEnable {
		return func(*client.Conn) *blockwise.BlockWise[*client.Conn] {
			return nil
		}
	}

	return func(cc *client.Conn) *blockwise.BlockWise[*client.Conn] {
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

func setupCSMExchangeHandler(cfg *client.Config, cc *client.Conn) chan struct{} {
	if cfg.CSMExchangeTimeout == 0 || cfg.DisablePeerTCPSignalMessageCSMs {
		return nil
	}

	csmExchangeDone := make(chan struct{})
	cc.SetTCPSignalReceivedHandler(func(code codes.Code) {
		if code == codes.CSM {
			select {
			case <-csmExchangeDone:
				// already closed
			default:
				close(csmExchangeDone)
			}
		}
	})
	return csmExchangeDone
}

func waitForCSMExchange(cfg *client.Config, cc *client.Conn, csmExchangeDone chan struct{}) error {
	if csmExchangeDone == nil {
		return nil
	}

	defer cc.SetTCPSignalReceivedHandler(nil)

	select {
	case <-time.After(cfg.CSMExchangeTimeout):
		err := fmt.Errorf("%v: timeout waiting for CSM exchange with peer", cc.RemoteAddr())
		cfg.Errors(err)
		cc.Close()
		return err
	case <-csmExchangeDone:
		return nil
	}
}

// tlsClientConfig returns cfg with the host of target as its ServerName when
// it has none, as tls.Dialer does.
func tlsClientConfig(cfg *tls.Config, target string) *tls.Config {
	if cfg.ServerName != "" {
		return cfg
	}
	colonPos := strings.LastIndex(target, ":")
	if colonPos == -1 {
		colonPos = len(target)
	}
	c := cfg.Clone()
	c.ServerName = target[:colonPos]
	return c
}

// Dial creates a client connection to the given target. With TLS, it runs
// the handshake before it returns, bounded by HandshakeTimeout.
// Unless the TLS config sets a ServerName, the host part of target is used,
// as with tls.Dialer, even when the config has a verification callback. A
// server certificate without a matching SAN, such as an OCF / iotivity-lite
// device certificate, therefore needs InsecureSkipVerify with a callback
// that verifies the chain and the identity: VerifyConnection, which also
// runs on a resumed session, unlike VerifyPeerCertificate.
func Dial(target string, opts ...Option) (*client.Conn, error) {
	cfg := client.DefaultConfig
	for _, o := range opts {
		o.TCPClientApply(&cfg)
	}

	conn, err := cfg.Dialer.DialContext(cfg.Ctx, cfg.Net, target)
	if err != nil {
		return nil, err
	}
	if cfg.TLSCfg != nil {
		tlsConn := tls.Client(conn, tlsClientConfig(cfg.TLSCfg, target))
		if err = dialTLSHandshake(&cfg, tlsConn); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = tlsConn
	}
	// Never append to the caller's variadic slice: it may share its backing array.
	clientOptions := make([]Option, len(opts)+1)
	copy(clientOptions, opts)
	clientOptions[len(opts)] = options.WithCloseSocket()
	return Client(conn, clientOptions...)
}

// dialTLSHandshake runs the TLS handshake of Dial, so Dial reports its
// failure. HandshakeTimeout bounds it, not the timeout of the dialer.
func dialTLSHandshake(cfg *client.Config, conn *tls.Conn) error {
	var ctx context.Context
	var cancel context.CancelFunc
	if cfg.HandshakeTimeout > 0 {
		ctx, cancel = context.WithTimeout(cfg.Ctx, cfg.HandshakeTimeout)
	} else {
		ctx, cancel = context.WithCancel(cfg.Ctx)
	}
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		return handshake.BoundMessage(err)
	}
	return nil
}

// Client creates client over tcp/tcp-tls connection.
func Client(conn net.Conn, opts ...Option) (*client.Conn, error) {
	cfg := client.DefaultConfig
	for _, o := range opts {
		o.TCPClientApply(&cfg)
	}
	if cfg.Errors == nil {
		cfg.Errors = func(error) {
			// default no-op
		}
	}
	if cfg.CreateInactivityMonitor == nil {
		cfg.CreateInactivityMonitor = func() client.InactivityMonitor {
			return inactivity.NewNilMonitor[*client.Conn]()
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
		errorsFunc(fmt.Errorf("tcp: %w", err))
	}

	createBlockWise := createBlockWiseFactory(&cfg)

	l := coapNet.NewConnWithErrors(conn, func(err error) {
		errorsFunc(fmt.Errorf("tcp: %v: %w", conn.RemoteAddr(), err))
	})
	l.SetHandshakeTimeout(cfg.HandshakeTimeout)
	monitor := cfg.CreateInactivityMonitor()
	cc := client.NewConnWithOpts(l,
		&cfg,
		client.WithBlockWise(createBlockWise),
		client.WithInactivityMonitor(monitor),
		client.WithRequestMonitor(cfg.RequestMonitor),
	)

	cfg.PeriodicRunner(func(now time.Time) bool {
		cc.CheckExpirations(now)
		return cc.Context().Err() == nil
	})

	csmExchangeDone := setupCSMExchangeHandler(&cfg, cc)

	go func() {
		err := cc.Run()
		if err != nil {
			cfg.Errors(fmt.Errorf("%v: %w", cc.RemoteAddr(), err))
		}
	}()

	if err := waitForCSMExchange(&cfg, cc, csmExchangeDone); err != nil {
		return nil, err
	}

	return cc, nil
}
