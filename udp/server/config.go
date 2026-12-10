package server

import (
	"fmt"
	"reflect"
	"time"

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

// OnNewConnFunc is the callback for new connections. It is called
// synchronously by the goroutine that creates the connection: the datagram
// read loop for connections opened by a peer, or the caller of Server.NewConn.
// Calls from these paths can run concurrently with each other and with other
// callbacks, so they are not serialized. When called from the read loop it must
// not wait for messages from the server.
type OnNewConnFunc = func(cc *udpClient.Conn)

type GetMIDFunc = func() int32

// DefaultMaxEndpointMessageIDs is the default number of retained peer sequences.
const DefaultMaxEndpointMessageIDs uint32 = 4096

// DefaultEvictIdleConnectionsAfter is the default idle time after which a
// connection may be evicted to make room for a new one at MaxConnections:
// MAX_TRANSMIT_SPAN (RFC 7252 section 4.8.2), the longest a peer retransmits a
// Confirmable message, so a retransmitted request still finds the connection
// that detects it as a duplicate (RFC 7252 section 4.5).
const DefaultEvictIdleConnectionsAfter = 45 * time.Second

// DefaultMaxConnections is the default number of connections a UDP server holds.
const DefaultMaxConnections uint32 = 4096

// EndpointMessageIDOverflowMode controls admission when the MID cache is full.
type EndpointMessageIDOverflowMode uint8

const (
	// EndpointMessageIDFailOpen admits peers with an untracked random sequence.
	EndpointMessageIDFailOpen EndpointMessageIDOverflowMode = iota
	// EndpointMessageIDFailClosed rejects peers until a cache entry can be evicted.
	EndpointMessageIDFailClosed
)

// EndpointMessageIDCacheConfig controls retention of outgoing peer sequences.
type EndpointMessageIDCacheConfig struct {
	// MaxEntries limits retained peers. Zero disables retention when Unlimited is false.
	MaxEntries uint32
	// Unlimited removes the limit and requires MaxEntries to be zero.
	// It may allow unbounded memory growth.
	Unlimited bool
	// OverflowMode selects behavior when no entry can be evicted.
	// A zero limit without Unlimited requires EndpointMessageIDFailOpen.
	OverflowMode EndpointMessageIDOverflowMode
}

// DefaultEndpointMessageIDCacheConfig returns the default bounded, fail-open configuration.
func DefaultEndpointMessageIDCacheConfig() EndpointMessageIDCacheConfig {
	return EndpointMessageIDCacheConfig{
		MaxEntries:   DefaultMaxEndpointMessageIDs,
		OverflowMode: EndpointMessageIDFailOpen,
	}
}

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
		OnNewConn: func(*udpClient.Conn) {
			// do nothing by default
		},
		RequestMonitor:                      noRequestMonitor,
		TransmissionNStart:                  1,
		TransmissionAcknowledgeTimeout:      time.Second * 2,
		TransmissionAcknowledgeRandomFactor: 1.5,
		TransmissionMaxRetransmit:           4,
		GetMID:                              message.GetMID,
		MTU:                                 udpClient.DefaultMTU,
		MaxPendingMessages:                  udpClient.DefaultMaxPendingMessages,
		MaxConnections:                      DefaultMaxConnections,
		EvictIdleConnectionsAfter:           DefaultEvictIdleConnectionsAfter,
		EndpointMessageIDCache:              DefaultEndpointMessageIDCacheConfig(),
		WriteTimeout:                        5 * time.Second,
	}
	opts.Handler = func(w *responsewriter.ResponseWriter[*udpClient.Conn], r *pool.Message) {
		if r.Type() == message.Confirmable && r.Code() >= 64 && r.Code() < 192 {
			w.Message().SetType(message.Reset)
			return
		}
		if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
			opts.Errors(fmt.Errorf("udp server: cannot set response: %w", err))
		}
	}
	return opts
}()

// noRequestMonitor is the default request monitor: it drops no message. A
// monitor runs as an active handler of its connection (see
// client.WithRequestMonitor), so New replaces this one with nil, which runs
// nothing. Options that wrap the previous monitor can still call it.
func noRequestMonitor(*udpClient.Conn, *pool.Message) (bool, error) {
	return false, nil
}

// isNoRequestMonitor reports whether f is noRequestMonitor itself, not a
// function that wraps it.
func isNoRequestMonitor(f udpClient.RequestMonitorFunc) bool {
	return f != nil && reflect.ValueOf(f).Pointer() == reflect.ValueOf(noRequestMonitor).Pointer()
}

type Config struct {
	config.Common[*udpClient.Conn]
	CreateInactivityMonitor udpClient.CreateInactivityMonitorFunc
	// GetMID contributes to the initial message ID for a newly tracked peer.
	// A random offset is added; subsequent connections reuse the peer's counter
	// while it remains in the server's endpoint cache.
	// It is called while the server's connection lock is held and must not block
	// or call back into the server. Its result does not determine the initial MID.
	GetMID                              GetMIDFunc
	Handler                             HandlerFunc
	OnNewConn                           OnNewConnFunc
	RequestMonitor                      udpClient.RequestMonitorFunc // the default drops nothing and, like nil, is not run
	TransmissionNStart                  uint32
	TransmissionAcknowledgeTimeout      time.Duration
	TransmissionAcknowledgeRandomFactor float64
	TransmissionMaxRetransmit           uint32
	MTU                                 uint16
	// MaxPendingMessages limits in-flight duplicate suppression per connection.
	// Zero disables in-flight tracking.
	MaxPendingMessages uint32
	// MaxConnections limits the connections the server holds; zero disables the
	// limit. It counts connections, one per remote and local address pair, so a
	// peer reaching a wildcard listener through several local addresses holds
	// several. Connections created by NewConn count as well. A closed connection
	// frees its slot once its close starts; connections still closing are
	// bounded separately. A connection keeps its slot until it is closed, so an
	// inactivity monitor or keepalive whose callback does not close the
	// connection keeps it counted.
	MaxConnections uint32
	// EvictIdleConnectionsAfter lets a server at MaxConnections admit a new peer
	// by evicting a connection that has neither received nor sent a datagram for
	// this long and has no work in flight: no active handler, no received
	// message waiting for one and no confirmable message waiting for its
	// acknowledgement, no request waiting for its response and no observation
	// (see client.Conn.Idle). Connections that have received a datagram least
	// recently go first. An evicted connection is closed like any other, so its
	// OnClose callbacks run; a blockwise transfer in progress on it is lost.
	// Nonpositive values disable eviction, so a full server refuses new peers.
	// The default, DefaultEvictIdleConnectionsAfter, keeps duplicate detection
	// for retransmitted requests; a shorter time admits new peers sooner at the
	// cost of handling a retransmitted request twice.
	EvictIdleConnectionsAfter time.Duration
	// WriteTimeout bounds a UDP write, including time waiting for the shared
	// socket. Nonpositive values disable the timeout; the default is five seconds.
	WriteTimeout time.Duration
	// EndpointMessageIDCache configures retained per-peer outgoing MID sequences.
	// Active peers and peers whose last connection closed less than
	// client.ExchangeLifetime ago cannot be evicted.
	// MID wraparound, caller-assigned IDs and process restarts are not tracked.
	EndpointMessageIDCache EndpointMessageIDCacheConfig
	// QBlockwiseMode is Disabled by default and supports plain UDP.
	QBlockwiseMode   blockwise.QBlockwiseMode
	QBlockwiseConfig blockwise.QBlockwiseConfig
}
