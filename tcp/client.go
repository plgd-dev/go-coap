package tcp

import (
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"time"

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

// Dial creates a client connection to the given target. With TLS, the
// handshake runs with the first message, the CSM, and HandshakeTimeout bounds
// it.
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
		// The connection runs the TLS handshake with its first read or write,
		// bounded by HandshakeTimeout rather than by the timeout of the dialer.
		conn = tls.Client(conn, tlsClientConfig(cfg.TLSCfg, target))
	}
	opts = append(opts, options.WithCloseSocket())
	return Client(conn, opts...)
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

	l := coapNet.NewConn(conn)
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
