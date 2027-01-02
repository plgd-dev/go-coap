package options

import (
	"time"

	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
)

// QBlockwiseMode selects datagram Q-Block behavior. Disabled remains the default.
type QBlockwiseMode = blockwise.QBlockwiseMode

// QBlockwiseConfig contains RFC 9177 Section 7.2 transfer parameters.
type QBlockwiseConfig = blockwise.QBlockwiseConfig

// QBlockwiseConfigOpt configures Q transfers independently of legacy blockwise.
type QBlockwiseConfigOpt struct {
	config QBlockwiseConfig
}

func (o QBlockwiseConfigOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.QBlockwiseConfig = o.config
}

func (o QBlockwiseConfigOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.QBlockwiseConfig = o.config
}

func (o QBlockwiseConfigOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.QBlockwiseConfig = o.config
}

// WithQBlockwiseConfig sets Q transfer parameters. Start from qblock.DefaultConfig
// for customization; a zero config uses defaults. MaxPayloads must match at both
// endpoints. Invalid parameters fail connection/server startup.
func WithQBlockwiseConfig(config QBlockwiseConfig) QBlockwiseConfigOpt {
	return QBlockwiseConfigOpt{config: config}
}

const (
	QBlockwiseDisabled = blockwise.QBlockwiseDisabled
	QBlockwiseAuto     = blockwise.QBlockwiseAuto
	QBlockwiseOnly     = blockwise.QBlockwiseOnly
)

// QBlockwiseOpt configures RFC 9177 selection on UDP and DTLS datagrams.
type QBlockwiseOpt struct {
	mode QBlockwiseMode
}

func (o QBlockwiseOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.QBlockwiseMode = o.mode
}

func (o QBlockwiseOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.QBlockwiseMode = o.mode
}

func (o QBlockwiseOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.QBlockwiseMode = o.mode
}

// WithQBlockwise selects Disabled, Auto, or Only for unicast datagram traffic.
// Auto and QOnly are experimental until the full RFC 9177 transfer lifecycle
// and interoperability suite are complete.
// Q Observe notifications use the registration token and recover missing payloads
// without re-registering. Proxy, multicast, and tokenless Q operations are rejected.
// Bodies are limited to 16 MiB and 65536 blocks.
// Q state is independently retained for RFC 9177 lifetimes rather than the
// legacy WithBlockwise timeout, with bounded per-peer and process-wide budgets.
func WithQBlockwise(mode QBlockwiseMode) QBlockwiseOpt {
	return QBlockwiseOpt{mode: mode}
}

// MaxPendingMessagesOpt configures in-flight duplicate suppression.
type MaxPendingMessagesOpt struct {
	maxPendingMessages uint32
}

func (o MaxPendingMessagesOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MaxPendingMessages = o.maxPendingMessages
}

func (o MaxPendingMessagesOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MaxPendingMessages = o.maxPendingMessages
}

func (o MaxPendingMessagesOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.MaxPendingMessages = o.maxPendingMessages
}

// WithMaxPendingMessages limits the number of in-flight Message IDs tracked per
// UDP/DTLS connection (default: 1024). Zero disables in-flight duplicate
// suppression without disabling the completed-response cache.
func WithMaxPendingMessages(maxPendingMessages uint32) MaxPendingMessagesOpt {
	return MaxPendingMessagesOpt{maxPendingMessages: maxPendingMessages}
}

// ResponseMessageCacheMaxEntriesOpt configures the completed-response cache.
type ResponseMessageCacheMaxEntriesOpt struct {
	maxEntries uint32
}

func (o ResponseMessageCacheMaxEntriesOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.ResponseMessageCacheMaxEntries = o.maxEntries
}

func (o ResponseMessageCacheMaxEntriesOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.ResponseMessageCacheMaxEntries = o.maxEntries
}

func (o ResponseMessageCacheMaxEntriesOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.ResponseMessageCacheMaxEntries = o.maxEntries
}

// WithResponseMessageCacheMaxEntries limits the responses each UDP/DTLS
// connection retains to answer duplicate requests (RFC 7252 §4.5).
//
// Zero selects the default limit of 1024. Unlike WithMaxPendingMessages
// (zero disables) and WithMaxConnections (zero means no limit), zero neither
// disables the cache nor removes the limit.
//
// Responses are kept for client.ExchangeLifetime after the request was
// received. When the cache is full, the oldest response, which expires first,
// is evicted; its message ID is remembered until shortly before the response
// would have expired, so that meanwhile a late duplicate is not processed
// again. The cache is keyed by 16-bit message ID, so a limit of 65536 or more
// never evicts; with OSCORE, whose verified requests and responses are kept
// apart from other messages, that takes 196608. The limit counts responses, not
// bytes: the worst case per connection is the limit times the largest response
// sent. See docs/udp/udp.md.
func WithResponseMessageCacheMaxEntries(maxEntries uint32) ResponseMessageCacheMaxEntriesOpt {
	return ResponseMessageCacheMaxEntriesOpt{maxEntries: maxEntries}
}

// LegacyACKBlock2ContinuationOpt enables processing of next-block requests
// carried by an Acknowledgement.
type LegacyACKBlock2ContinuationOpt struct{}

func (LegacyACKBlock2ContinuationOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.LegacyACKBlock2Continuation = true
}

func (LegacyACKBlock2ContinuationOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.LegacyACKBlock2Continuation = true
}

func (LegacyACKBlock2ContinuationOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.LegacyACKBlock2Continuation = true
}

// WithLegacyACKBlock2Continuation enables processing of the next-block request
// that go-coap v3.9.1 and older (and v2) send inside the Acknowledgement of a
// Confirmable Block2 response or notification. It is off by default, because
// RFC 7252 Section 4.2 requires an Acknowledgement that carries a request to be
// silently ignored; such an Acknowledgement then does not confirm the
// Confirmable message with its message ID either.
//
// With the option, an Acknowledgement that carries a request is processed only
// if its Block2 option asks for a later block (NUM > 0), it has no Block1
// option, no payload and no unknown critical option, and it acknowledges a
// pending Confirmable Block2 block with more to come that this endpoint sent,
// by message ID and token. It then confirms that block, and the next block is
// sent as a Confirmable message with a new message ID, as those versions
// expect. Any other such Acknowledgement, including a duplicate, is ignored and
// gets no response. Ignored Acknowledgements are reported to the debug log, if
// one is configured, without rate limiting.
//
// Enable it only to interoperate with such peers: without it, they cannot
// receive multi-block Confirmable responses or notifications from this endpoint.
// It does not help OSCORE peers, whose Block2 option is protected inside the
// message, so the Acknowledgement carries no outer Block2 option.
// Applies to UDP and DTLS clients and servers.
func WithLegacyACKBlock2Continuation() LegacyACKBlock2ContinuationOpt {
	return LegacyACKBlock2ContinuationOpt{}
}

// MessageIDReuseOpt lets a connection use a message ID again early.
type MessageIDReuseOpt struct{}

func (MessageIDReuseOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MessageIDReuse = true
}

func (MessageIDReuseOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MessageIDReuse = true
}

func (MessageIDReuseOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.MessageIDReuse = true
}

// WithMessageIDReuse lets a connection send a message with a message ID that it
// used for another message to the same peer within the exchange lifetime of 247
// seconds. RFC 7252 section 4.4 forbids that: a peer that remembers the ID takes
// the message for a duplicate and does not process it, as go-coap itself does.
//
// By default such a message is not sent, and the call returns an error that wraps
// udpClient.ErrMessageIDsInUse. As there are 65536 message IDs, that happens to a
// connection that starts more than about 260 messages per second for minutes, or
// 65536 in a shorter time; each block of a body is a message. Enable the option
// only for peers that are known to forget message IDs sooner.
// Applies to UDP and DTLS clients and servers.
func WithMessageIDReuse() MessageIDReuseOpt {
	return MessageIDReuseOpt{}
}

// EvictIdleConnectionsOpt configures when a UDP server at its connection limit
// may evict an idle connection.
type EvictIdleConnectionsOpt struct {
	after time.Duration
}

func (o EvictIdleConnectionsOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.EvictIdleConnectionsAfter = o.after
}

// WithEvictIdleConnectionsAfter lets a UDP server at its connection limit (see
// WithMaxConnections) admit a new peer by evicting one of the connections that
// have received a datagram least recently, if it has neither received nor sent
// one for the given time (default: 45s) and has no work in flight. A value of
// zero or less disables eviction, so a full server refuses new peers. See
// udpServer.Config.EvictIdleConnectionsAfter.
func WithEvictIdleConnectionsAfter(after time.Duration) EvictIdleConnectionsOpt {
	return EvictIdleConnectionsOpt{after: after}
}

// EndpointMessageIDOverflowMode selects the UDP server MID cache overflow policy.
type EndpointMessageIDOverflowMode = udpServer.EndpointMessageIDOverflowMode

// EndpointMessageIDCacheConfig configures the UDP server MID cache.
type EndpointMessageIDCacheConfig = udpServer.EndpointMessageIDCacheConfig

const (
	EndpointMessageIDFailOpen   = udpServer.EndpointMessageIDFailOpen
	EndpointMessageIDFailClosed = udpServer.EndpointMessageIDFailClosed
)

// DefaultEndpointMessageIDCacheConfig returns the default bounded, fail-open configuration.
func DefaultEndpointMessageIDCacheConfig() EndpointMessageIDCacheConfig {
	return udpServer.DefaultEndpointMessageIDCacheConfig()
}

// EndpointMessageIDCacheOpt configures the UDP server's per-peer MID cache.
type EndpointMessageIDCacheOpt struct {
	config EndpointMessageIDCacheConfig
}

func (o EndpointMessageIDCacheOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.EndpointMessageIDCache = o.config
}

// WithEndpointMessageIDCache configures UDP server peer MID retention.
// The default is 4096 entries with fail-open overflow. MaxEntries zero disables
// retention and requires fail-open, unless Unlimited is true. Unlimited
// requires MaxEntries zero and may cause unbounded memory growth.
// Active peers and peers whose last connection closed less than
// client.ExchangeLifetime ago are retained. Fail-open admits new peers with
// untracked sequences, potentially reusing MIDs; fail-closed rejects them.
// Spoofed UDP addresses can trigger the overflow policy and consume active peer
// slots; use WithMaxConnections to bound those slots.
// MID wraparound, caller-assigned IDs and process restarts are not tracked.
func WithEndpointMessageIDCache(config EndpointMessageIDCacheConfig) EndpointMessageIDCacheOpt {
	return EndpointMessageIDCacheOpt{config: config}
}

// ClosingConnectionsLimitConfig configures the UDP server closing-connection limits.
type ClosingConnectionsLimitConfig = udpServer.ClosingConnectionsLimitConfig

const (
	DefaultMaxClosingConns        = udpServer.DefaultMaxClosingConns
	DefaultMaxClosingConnsPerPeer = udpServer.DefaultMaxClosingConnsPerPeer
)

// DefaultClosingConnectionsLimitConfig returns the default closing-connection limits.
func DefaultClosingConnectionsLimitConfig() ClosingConnectionsLimitConfig {
	return udpServer.DefaultClosingConnectionsLimitConfig()
}

// ClosingConnectionsLimitOpt configures the UDP server's closing-connection limits.
type ClosingConnectionsLimitOpt struct {
	config ClosingConnectionsLimitConfig
}

func (o ClosingConnectionsLimitOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.ClosingConnectionsLimit = o.config
}

// WithClosingConnectionsLimit bounds admission of new UDP server connections
// while closed connections are still closing. A connection counts as closing
// from the start of its close until its active handlers have returned and its
// OnClose callbacks have finished; meanwhile it holds a goroutine and its
// session, but no longer counts against WithMaxConnections.
// MaxTotal (default 4096) limits admission server-wide: while MaxTotal
// connections are closing, no connection is created for a new peer and
// existing connections are still served; a peer with exactly one closing
// connection and no open one still gets a replacement, but only while fewer
// than 2*MaxTotal connections are closing. MaxPerPeer (default 2) limits
// closing connections of one remote endpoint: no connection is created for it
// while that many are closing. The limits bound admission, not closing: the
// connections that are already open can still close beyond them. Zero selects
// the default; negative values make Serve fail. The limits also apply to
// Server.NewConn, which returns udp/server ErrClosingConnectionsLimit or
// ErrPeerClosingConnectionsLimit.
//
// The limits bound the state pinned when handlers or OnClose callbacks are
// slow and peers, possibly with spoofed source addresses (for example a
// malformed first datagram makes the server close the new connection at once),
// keep creating connections. A too low MaxTotal lets such a flood lock out new
// legitimate peers until handlers and callbacks return; a too high one lets it
// pin more memory. Refused datagrams are dropped without an ACK, RST or 5.03
// reply, which RFC 7252 Section 4.2 otherwise expects for a Confirmable
// message: a reply would send traffic toward possibly spoofed addresses
// (RFC 7252 Sections 11.3 and 11.4). Recovery is best effort: the peer
// retransmits a Confirmable request only for MAX_TRANSMIT_SPAN (45 seconds by
// default) and never retransmits a Non-confirmable one. Refusals of incoming
// datagrams are reported to the error handler at most once per minute for each
// limit, server-wide, so a report is a sample, not a count; a refused NewConn
// is reported only through its returned error. Keep handlers and OnClose callbacks
// short, and make handlers return once cc.Context() is done.
func WithClosingConnectionsLimit(config ClosingConnectionsLimitConfig) ClosingConnectionsLimitOpt {
	return ClosingConnectionsLimitOpt{config: config}
}

// TransmissionOpt transmission options.
type TransmissionOpt struct {
	transmissionNStart                  uint32
	transmissionAcknowledgeTimeout      time.Duration
	transmissionAcknowledgeRandomFactor float64
	hasAcknowledgeRandomFactor          bool
	transmissionMaxRetransmit           uint32
}

func (o TransmissionOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.TransmissionNStart = o.transmissionNStart
	cfg.TransmissionAcknowledgeTimeout = o.transmissionAcknowledgeTimeout
	if o.hasAcknowledgeRandomFactor {
		cfg.TransmissionAcknowledgeRandomFactor = o.transmissionAcknowledgeRandomFactor
	}
	cfg.TransmissionMaxRetransmit = o.transmissionMaxRetransmit
}

func (o TransmissionOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.TransmissionNStart = o.transmissionNStart
	cfg.TransmissionAcknowledgeTimeout = o.transmissionAcknowledgeTimeout
	if o.hasAcknowledgeRandomFactor {
		cfg.TransmissionAcknowledgeRandomFactor = o.transmissionAcknowledgeRandomFactor
	}
	cfg.TransmissionMaxRetransmit = o.transmissionMaxRetransmit
}

func (o TransmissionOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.TransmissionNStart = o.transmissionNStart
	cfg.TransmissionAcknowledgeTimeout = o.transmissionAcknowledgeTimeout
	if o.hasAcknowledgeRandomFactor {
		cfg.TransmissionAcknowledgeRandomFactor = o.transmissionAcknowledgeRandomFactor
	}
	cfg.TransmissionMaxRetransmit = o.transmissionMaxRetransmit
}

// WithTransmission sets options for (re)transmission of Confirmable messages.
// The optional acknowledgeRandomFactor defaults to the value in the config (1.5).
func WithTransmission(transmissionNStart uint32,
	transmissionAcknowledgeTimeout time.Duration,
	transmissionMaxRetransmit uint32,
	acknowledgeRandomFactor ...float64,
) TransmissionOpt {
	opt := TransmissionOpt{
		transmissionNStart:             transmissionNStart,
		transmissionAcknowledgeTimeout: transmissionAcknowledgeTimeout,
		transmissionMaxRetransmit:      transmissionMaxRetransmit,
	}
	if len(acknowledgeRandomFactor) > 0 {
		opt.transmissionAcknowledgeRandomFactor = acknowledgeRandomFactor[0]
		opt.hasAcknowledgeRandomFactor = true
	}
	return opt
}

// MTUOpt transmission options.
type MTUOpt struct {
	mtu uint16
}

func (o MTUOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MTU = o.mtu
}

func (o MTUOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MTU = o.mtu
}

func (o MTUOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.MTU = o.mtu
}

// WithMTU sets the size of the largest datagram that a UDP client connection or
// a DTLS connection processes. A DTLS listener needs a larger receive buffer
// for an MTU above 5876 bytes, see piondtls.WithReceiveBufferSize of
// pion/dtls v4; dtls.Dial sets it.
func WithMTU(mtu uint16) MTUOpt {
	return MTUOpt{
		mtu: mtu,
	}
}
