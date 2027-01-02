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
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
)

// The HandlerFunc type is an adapter to allow the use of
// ordinary functions as COAP handlers.
type HandlerFunc = func(*responsewriter.ResponseWriter[*udpClient.Conn], *pool.Message)

type ErrorFunc = func(error)

// OnNewConnFunc is the callback for new connections.
type OnNewConnFunc = func(*udpClient.Conn)

type GetMIDFunc = func() int32

// DefaultMaxConnections is the default number of connections served at once.
const DefaultMaxConnections uint32 = 4096

var DefaultConfig = func() Config {
	opts := Config{
		Common: config.NewCommon[*udpClient.Conn](),
		CreateInactivityMonitor: func() udpClient.InactivityMonitor {
			timeout := time.Second * 16
			onInactive := func(cc *udpClient.Conn) {
				_ = cc.Close()
			}
			return udpClient.DeferInactivityWhileConfirmableMessagesPending(inactivity.New(timeout, onInactive))
		},
		RequestMonitor: func(*udpClient.Conn, *pool.Message) (bool, error) {
			return false, nil
		},
		OnNewConn: func(*udpClient.Conn) {
			// do nothing by default
		},
		TransmissionNStart:                  1,
		TransmissionAcknowledgeTimeout:      time.Second * 2,
		TransmissionAcknowledgeRandomFactor: 1.5,
		TransmissionMaxRetransmit:           4,
		HandshakeTimeout:                    handshake.DefaultTimeout,
		MaxPendingHandshakes:                handshake.DefaultLimit,
		GetMID:                              message.GetMID,
		MTU:                                 udpClient.DefaultMTU,
		MaxPendingMessages:                  udpClient.DefaultMaxPendingMessages,
		MaxConnections:                      DefaultMaxConnections,
		ResponseMessageCacheMaxEntries:      udpClient.DefaultResponseMessageCacheMaxEntries,
		WriteTimeout:                        5 * time.Second,
	}
	opts.Handler = func(w *responsewriter.ResponseWriter[*udpClient.Conn], r *pool.Message) {
		if r.Type() == message.Confirmable && r.Code() >= 64 && r.Code() < 192 {
			w.Message().SetType(message.Reset)
			return
		}
		if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
			opts.Errors(fmt.Errorf("dtls server: cannot set response: %w", err))
		}
	}
	return opts
}()

type Config struct {
	config.Common[*udpClient.Conn]
	CreateInactivityMonitor             func() udpClient.InactivityMonitor
	GetMID                              GetMIDFunc
	Handler                             HandlerFunc
	OnNewConn                           OnNewConnFunc
	RequestMonitor                      udpClient.RequestMonitorFunc
	TransmissionNStart                  uint32
	TransmissionAcknowledgeTimeout      time.Duration
	TransmissionAcknowledgeRandomFactor float64
	TransmissionMaxRetransmit           uint32
	HandshakeTimeout                    time.Duration
	MTU                                 uint16
	// UnmatchedResponseHandler can claim responses and notifications that no
	// request or observation of their connection matches; see
	// options.WithUnmatchedResponseHandler.
	UnmatchedResponseHandler udpClient.UnmatchedResponseHandlerFunc
	// MaxPendingHandshakes limits concurrent server-side handshakes.
	// Zero disables the limit.
	MaxPendingHandshakes uint32
	// MaxConnections limits the connections served at once; zero disables the
	// limit. At the limit the server accepts no connection until one closes,
	// and a connection counts only after its handshake.
	MaxConnections uint32
	// MaxConnectionsPerHost limits the connections of one remote host, that is
	// one IP address, served at once; zero, the default, means no limit. A new
	// connection of a host at its limit is closed before its handshake. A
	// connection counts only after its handshake, so one whose host reaches
	// the limit meanwhile is closed after it.
	MaxConnectionsPerHost uint32
	// HostIPv6PrefixLength is the number of leading bits of an IPv6 address that
	// identify a host for MaxConnectionsPerHost, see
	// options.WithHostIPv6PrefixLength; zero means the whole address.
	HostIPv6PrefixLength uint8
	// MaxPendingMessages limits in-flight duplicate suppression per connection.
	// Zero disables in-flight tracking.
	MaxPendingMessages uint32
	// ResponseMessageCacheMaxEntries limits the responses retained per
	// connection to answer duplicate requests (RFC 7252 §4.5). Zero selects
	// the default limit of 1024: unlike MaxPendingMessages and
	// MaxConnections, zero neither disables the cache nor removes the
	// limit. The cache is keyed by 16-bit message ID, so 65536 or more (196608
	// with OSCORE) never evicts. When full, the response that expires first is
	// evicted and its message ID remembered for most of its lifetime, so a late
	// duplicate is not processed again. The limit counts responses, not bytes;
	// see docs/udp/udp.md.
	ResponseMessageCacheMaxEntries uint32
	// LegacyACKBlock2Continuation is off by default; see
	// options.WithLegacyACKBlock2Continuation.
	LegacyACKBlock2Continuation bool
	// WriteTimeout bounds network writes. Nonpositive values disable the timeout.
	WriteTimeout time.Duration
	// QBlockwiseMode is Disabled by default.
	QBlockwiseMode   blockwise.QBlockwiseMode
	QBlockwiseConfig blockwise.QBlockwiseConfig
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
