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

// DefaultMaxClosingConns is the default server-wide limit of closing
// connections, see ClosingConnectionsLimitConfig.MaxTotal.
const DefaultMaxClosingConns = 4096

// DefaultMaxClosingConnsPerPeer is the default per-peer limit of closing
// connections, see ClosingConnectionsLimitConfig.MaxPerPeer.
const DefaultMaxClosingConnsPerPeer = 2

// ClosingConnectionsLimitConfig bounds admission of new connections while
// closed connections are still closing. A connection counts as closing from
// the start of its close until its active handlers have returned and its
// OnClose callbacks have finished; meanwhile it holds a goroutine and its
// session, but no longer counts against MaxConnections. The limits bound that
// state when handlers or OnClose callbacks are slow and peers (possibly with
// spoofed source addresses) keep creating connections. Refused datagrams are
// dropped without a reply. The limits do not bound how many connections can be
// open at once, and connections that are already open may still close
// together beyond them.
//
// A handler or OnClose callback that never returns, for example one that
// ignores the connection's context, keeps its connection closing for good.
// Handlers should return once cc.Context() is done.
//
// The limits are read when the server is created. They apply to connections
// created for incoming datagrams and to Server.NewConn alike.
type ClosingConnectionsLimitConfig struct {
	// MaxTotal limits admission server-wide. At this limit no connection is
	// created for a new peer (ErrClosingConnectionsLimit); existing
	// connections keep being served, and a peer with exactly one closing
	// connection and no open one gets a replacement, so that a peer that
	// reconnects while its previous connection closes stays reachable. A
	// replacement takes a peer to at most two closing connections whatever
	// MaxPerPeer is, so connections created while the limit is reached keep
	// the closing connections at most 2*MaxTotal; connections that were
	// already open can still close beyond that. A peer whose close has
	// already finished counts as new again. Zero means DefaultMaxClosingConns;
	// negative values make Serve fail.
	MaxTotal int
	// MaxPerPeer limits closing connections of one peer (remote endpoint,
	// whatever local address its connections were keyed by): no connection is
	// created for it while that many are closing
	// (ErrPeerClosingConnectionsLimit). With MaxPerPeer 1 a peer gets no
	// replacement until its previous connection has finished closing, even
	// below MaxTotal. Zero means DefaultMaxClosingConnsPerPeer; negative
	// values make Serve fail.
	MaxPerPeer int
}

// DefaultClosingConnectionsLimitConfig returns the default closing-connection limits.
func DefaultClosingConnectionsLimitConfig() ClosingConnectionsLimitConfig {
	return ClosingConnectionsLimitConfig{
		MaxTotal:   DefaultMaxClosingConns,
		MaxPerPeer: DefaultMaxClosingConnsPerPeer,
	}
}

// resolve replaces zero limits with their defaults.
func (c ClosingConnectionsLimitConfig) resolve() ClosingConnectionsLimitConfig {
	if c.MaxTotal == 0 {
		c.MaxTotal = DefaultMaxClosingConns
	}
	if c.MaxPerPeer == 0 {
		c.MaxPerPeer = DefaultMaxClosingConnsPerPeer
	}
	return c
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
		ResponseMessageCacheMaxEntries:      udpClient.DefaultResponseMessageCacheMaxEntries,
		EndpointMessageIDCache:              DefaultEndpointMessageIDCacheConfig(),
		ClosingConnectionsLimit:             DefaultClosingConnectionsLimitConfig(),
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
	// ResponseMessageCacheMaxEntries limits the responses retained per
	// connection to answer duplicate requests (RFC 7252 §4.5). Zero selects
	// the default limit of 1024: unlike MaxPendingMessages and
	// MaxConnections, zero neither disables the cache nor removes the
	// limit. The cache is keyed by 16-bit message ID, so 65536 or more never
	// evicts. When full, the response that expires first is evicted and its
	// message ID remembered for most of its lifetime, so a late duplicate
	// is not processed again. The limit counts responses, not bytes; see docs/udp/udp.md.
	ResponseMessageCacheMaxEntries uint32
	// WriteTimeout bounds a UDP write, including time waiting for the shared
	// socket. Nonpositive values disable the timeout; the default is five seconds.
	WriteTimeout time.Duration
	// EndpointMessageIDCache configures retained per-peer outgoing MID sequences.
	// Active peers and peers whose last connection closed less than
	// client.ExchangeLifetime ago cannot be evicted.
	// MID wraparound, caller-assigned IDs and process restarts are not tracked.
	EndpointMessageIDCache EndpointMessageIDCacheConfig
	// ClosingConnectionsLimit bounds admission of new connections while closed
	// connections are still closing (see ClosingConnectionsLimitConfig).
	ClosingConnectionsLimit ClosingConnectionsLimitConfig
	// QBlockwiseMode is Disabled by default and supports plain UDP.
	QBlockwiseMode   blockwise.QBlockwiseMode
	QBlockwiseConfig blockwise.QBlockwiseConfig
}
