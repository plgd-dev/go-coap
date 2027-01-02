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
// callbacks, so they are not serialized.
//
// The connection processes no message before the callback returns, and
// Server.NewConn does not return it before then: Server.NewConn calls for the
// same peer from other goroutines wait until the callback returns. The
// callback may set up the connection, for example add OnClose callbacks or
// store it, and start exchanges without waiting for them. It should return
// promptly: meanwhile no message of the peer is processed, not even the
// acknowledgement of a confirmable message the callback sent, which is then
// retransmitted.
//
// When called from the read loop, for a connection opened by a peer, the
// server reads no datagram of any peer until the callback returns. The
// callback must then not wait for any message the server receives, from this
// or any other peer, and must not call Server.NewConn at all: Server.NewConn
// may wait for the callback of another connection, or of this one, and so
// stall the whole server.
//
// When called from Server.NewConn, the read loop keeps serving other peers
// and holds the datagrams of this peer received meanwhile, as many as the
// received message queue takes (at least one); once the callback returns,
// they are processed in order by a goroutine of their own, or dropped if the
// connection was closed or the server stops. Server.NewConn returns as soon
// as the callback has returned, without waiting for them, so a callback that
// processing one runs, such as a RequestMonitor, may wait for what the
// caller does once Server.NewConn returns, and may call Server.NewConn for
// this peer, which returns the connection. Datagrams the peer sends
// meanwhile are held too and processed after the earlier ones. OnNewConn
// must not wait for messages from this peer, such as the response to a
// request, nor call Server.NewConn for this peer, which would wait for
// OnNewConn itself until the connection is closed or the server stops.
// Server.NewConn for another peer may wait for that peer's callback, so
// callbacks must not call Server.NewConn for each other's peers. One cycle
// remains: a caller that, once Server.NewConn returns, waits for a reply of
// the peer while a callback run for a held datagram, such as its
// RequestMonitor, waits for that caller deadlocks, because the reply is held
// behind that datagram.
//
// A Server.NewConn call that waits for a callback for 5 seconds reports it
// to the Errors callback, once, and keeps waiting: the callback may just be
// slow, though it should return promptly, or it may wait for that very call.
// If the callback panics, the connection is closed and its held datagrams
// are dropped; the panic is not recovered.
type OnNewConnFunc = func(cc *udpClient.Conn)

type GetMIDFunc = func() int32

// DefaultMaxEndpointMessageIDs is the default number of retained peer
// sequences.
const DefaultMaxEndpointMessageIDs uint32 = 4096

// DefaultEvictIdleConnectionsAfter is the default idle time after which a
// connection may be evicted to make room for a new one at MaxConnections:
// MAX_TRANSMIT_SPAN (RFC 7252 section 4.8.2), so that the peer has stopped
// retransmitting a Confirmable request it sent before the connection went
// idle. Duplicate detection (RFC 7252 section 4.5) is not preserved: the
// evicted connection's message IDs and cached responses are lost, and a
// duplicate the network delays for up to EXCHANGE_LIFETIME reaches a new
// connection and is handled again, as after any close of a connection.
const DefaultEvictIdleConnectionsAfter = 45 * time.Second

// DefaultMaxConnections is the default number of connections a UDP server
// holds.
const DefaultMaxConnections uint32 = 4096

// EndpointMessageIDOverflowMode controls admission when the MID cache is full.
type EndpointMessageIDOverflowMode uint8

const (
	// EndpointMessageIDFailOpen admits peers with an untracked random sequence.
	EndpointMessageIDFailOpen EndpointMessageIDOverflowMode = iota
	// EndpointMessageIDFailClosed rejects peers until a cache entry can be
	// evicted.
	EndpointMessageIDFailClosed
)

// EndpointMessageIDCacheConfig controls retention of outgoing peer sequences.
type EndpointMessageIDCacheConfig struct {
	// MaxEntries limits retained peers. Zero disables retention when
	// Unlimited is false.
	MaxEntries uint32
	// Unlimited removes the limit and requires MaxEntries to be zero.
	// It may allow unbounded memory growth.
	Unlimited bool
	// OverflowMode selects behavior when no entry can be evicted.
	// A zero limit without Unlimited requires EndpointMessageIDFailOpen.
	OverflowMode EndpointMessageIDOverflowMode
}

// DefaultEndpointMessageIDCacheConfig returns the default bounded, fail-open
// configuration.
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
	// MaxTotal limits admission server-wide. While MaxTotal connections are
	// closing, no connection is created for a new peer
	// (ErrClosingConnectionsLimit) and existing connections keep being served.
	// A peer with exactly one closing connection and no open one still gets a
	// replacement, so that a peer that reconnects while its previous
	// connection closes stays reachable, but only while fewer than 2*MaxTotal
	// connections are closing, whatever MaxPerPeer is. A peer whose close has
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

// DefaultClosingConnectionsLimitConfig returns the default
// closing-connection limits.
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
		EvictIdleConnectionsAfter:           DefaultEvictIdleConnectionsAfter,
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
	// UnmatchedResponseHandler can claim responses and notifications that no
	// request or observation of their connection matches; see
	// options.WithUnmatchedResponseHandler.
	UnmatchedResponseHandler udpClient.UnmatchedResponseHandlerFunc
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
	// MaxConnectionsPerHost limits the connections the server holds of one
	// remote host, that is one IP address, whatever its ports, a link-local one
	// per interface where that is known; zero, the default, means no limit.
	// Connections count as for MaxConnections, those created by NewConn
	// included. No connection is created for a host at its limit, and none is
	// evicted to make room for one. Plain UDP does not verify source addresses,
	// so a sender that forges the address of a host can use up its slots; see
	// docs/udp/udp.md.
	MaxConnectionsPerHost uint32
	// HostIPv6PrefixLength is the number of leading bits of an IPv6 address that
	// identify a host for MaxConnectionsPerHost, see
	// options.WithHostIPv6PrefixLength; zero means the whole address.
	HostIPv6PrefixLength uint8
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
	// EvictIdleConnectionsAfter lets a server at MaxConnections admit a new peer
	// by evicting a connection that has neither received nor sent a datagram for
	// this long and has no work in flight: no active handler, no received
	// message waiting for one, no confirmable message waiting for its
	// acknowledgement, no request waiting for its response, no observation
	// (see client.Conn.Idle) and no write in progress; a finished write to the
	// peer counts as a datagram sent. Connections that have received a datagram
	// least recently go first, in an approximate order; a
	// connection NewConn finds or creates is protected until NewConn returns
	// and then for TransmissionAcknowledgeTimeout. An evicted connection is
	// closed like any other, so its OnClose callbacks run; its duplicate
	// detection and a blockwise transfer in progress on it are lost. The server
	// does not know about observations registered with its handlers or delayed
	// responses, so it may evict their connections between two messages.
	// A value of zero or less disables eviction, so a full server refuses new
	// peers. With EndpointMessageIDFailClosed, a peer the full message ID cache
	// refuses is refused before eviction, and the cache keeps the sequences of
	// closed connections for a while, so size EndpointMessageIDCache.MaxEntries
	// well above MaxConnections or eviction rarely admits anyone. See
	// DefaultEvictIdleConnectionsAfter and docs/udp/udp.md.
	EvictIdleConnectionsAfter time.Duration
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
