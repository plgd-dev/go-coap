package server

import (
	"fmt"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	"github.com/plgd-dev/go-coap/v3/internal/connserver"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
)

// The HandlerFunc type is an adapter to allow the use of
// ordinary functions as COAP handlers.
type HandlerFunc = func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message)

type ErrorFunc = func(error)

type GoPoolFunc = func(func()) error

// OnNewConnFunc is the callback for new connections.
type OnNewConnFunc = func(*client.Conn)

// DefaultMaxConnections is the default number of connections served at once.
const DefaultMaxConnections uint32 = 4096

var DefaultConfig = func() Config {
	opts := Config{
		Common: config.NewCommon[*client.Conn](),
		CreateInactivityMonitor: func() client.InactivityMonitor {
			maxRetries := uint32(2)
			timeout := time.Second * 16
			onInactive := func(cc *client.Conn) {
				_ = cc.Close()
			}
			keepalive := inactivity.NewKeepAlive(maxRetries, onInactive, func(cc *client.Conn, receivePong func()) (func(), error) {
				return cc.AsyncPing(receivePong)
			})
			return inactivity.New(timeout/time.Duration(maxRetries+1), keepalive.OnInactive)
		},
		OnNewConn: func(*client.Conn) {
			// do nothing by default
		},
		RequestMonitor: func(*client.Conn, *pool.Message) (bool, error) {
			return false, nil
		},
		ConnectionCacheSize:  2 * 1024,
		HandshakeTimeout:     handshake.DefaultTimeout,
		MaxPendingHandshakes: handshake.DefaultLimit,
		MaxConnections:       DefaultMaxConnections,
		WriteTimeout:         5 * time.Second,
	}
	opts.Handler = func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
			opts.Errors(fmt.Errorf("server handler: cannot set response: %w", err))
		}
	}
	return opts
}()

type Config struct {
	config.Common[*client.Conn]
	CreateInactivityMonitor         client.CreateInactivityMonitorFunc
	Handler                         HandlerFunc
	OnNewConn                       OnNewConnFunc
	RequestMonitor                  client.RequestMonitorFunc
	ConnectionCacheSize             uint16
	DisablePeerTCPSignalMessageCSMs bool
	DisableTCPSignalMessageCSM      bool
	// MaxUnsplitBodySize limits the body of a message that is sent whole
	// because it cannot be sent in blocks; nonpositive values, the default,
	// disable the limit. See options.WithMaxUnsplitBodySize.
	MaxUnsplitBodySize int64
	// HandshakeTimeout bounds TLS handshake duration; nonpositive values disable it.
	HandshakeTimeout time.Duration
	// MaxPendingHandshakes limits concurrent TLS handshakes; zero disables the limit.
	MaxPendingHandshakes uint32
	// MaxConnections limits the connections served at once; zero disables the
	// limit. At the limit the server accepts no connection until one closes,
	// and with TLS a connection counts only after its handshake.
	MaxConnections uint32
	// MaxConnectionsPerHost limits the connections of one remote host, that is
	// one IP address, served at once; zero, the default, means no limit. A new
	// connection of a host at its limit is closed as soon as it is accepted,
	// with TLS before its handshake. With TLS a connection counts only after
	// its handshake, so one whose host reaches the limit meanwhile is closed
	// after it.
	MaxConnectionsPerHost uint32
	// HostIPv6PrefixLength is the number of leading bits of an IPv6 address that
	// identify a host for MaxConnectionsPerHost, see
	// options.WithHostIPv6PrefixLength; zero means the whole address.
	HostIPv6PrefixLength uint8
	// WriteTimeout bounds network writes. Nonpositive values disable the timeout.
	// On TCP and TLS it bounds waiting for other writes and for the TLS
	// handshake, and then the write of the message from its start, so one
	// message may take up to twice WriteTimeout in all.
	WriteTimeout time.Duration
}

// serveConfig configures the checks of the expirations of the connections
// and the accept loop of Serve, which adds what the server itself provides.
func (cfg *Config) serveConfig() connserver.ServeConfig {
	limits := acceptloop.Limits{
		MaxPendingHandshakes:  cfg.MaxPendingHandshakes,
		HandshakeTimeout:      cfg.HandshakeTimeout,
		MaxConnections:        cfg.MaxConnections,
		MaxConnectionsPerHost: cfg.MaxConnectionsPerHost,
		HostIPv6PrefixLength:  cfg.HostIPv6PrefixLength,
	}
	return connserver.ServeConfig{PeriodicRunner: cfg.PeriodicRunner, Errors: cfg.Errors, Limits: limits}
}
