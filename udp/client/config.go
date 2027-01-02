package client

import (
	"fmt"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
)

const DefaultMTU = 1472

const DefaultMaxPendingMessages uint32 = 1024

// DefaultResponseMessageCacheMaxEntries is the default limit of responses a
// connection retains to answer duplicate requests; see
// Config.ResponseMessageCacheMaxEntries.
const DefaultResponseMessageCacheMaxEntries uint32 = 1024

var DefaultConfig = func() Config {
	opts := Config{
		Common: config.NewCommon[*Conn](),
		CreateInactivityMonitor: func() InactivityMonitor {
			return inactivity.NewNilMonitor[*Conn]()
		},
		RequestMonitor: func(*Conn, *pool.Message) (bool, error) {
			return false, nil
		},
		Dialer:                              &net.Dialer{Timeout: time.Second * 3},
		Net:                                 "udp",
		TransmissionNStart:                  1,
		TransmissionAcknowledgeTimeout:      time.Second * 2,
		TransmissionAcknowledgeRandomFactor: 1.5,
		TransmissionMaxRetransmit:           4,
		GetMID:                              message.GetMID,
		MTU:                                 DefaultMTU,
		MaxPendingMessages:                  DefaultMaxPendingMessages,
		HandshakeTimeout:                    handshake.DefaultTimeout,
		ResponseMessageCacheMaxEntries:      DefaultResponseMessageCacheMaxEntries,
	}
	opts.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if r.Type() == message.Confirmable && codes.IsResponseClassCode(r.Code()) {
			w.Message().SetType(message.Reset)
			return
		}
		switch r.Code() {
		case codes.GET, codes.POST, codes.PUT, codes.DELETE, codes.FETCH, codes.PATCH, codes.IPATCH:
			if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
				opts.Errors(fmt.Errorf("udp client: cannot set response: %w", err))
			}
		}
	}
	return opts
}()

type Config struct {
	config.Common[*Conn]
	CreateInactivityMonitor CreateInactivityMonitorFunc
	RequestMonitor          RequestMonitorFunc
	// UnmatchedResponseHandler can claim response-class messages not matched by
	// a request handler or active Observe registration. Returning true treats
	// the message as handled (an unmatched CON response receives an Empty ACK);
	// returning false leaves it unmatched (an unmatched CON response receives
	// an Empty RST). While too many handlers of the connection run (see
	// client.ReceivedMessageReader.HandlerLimitReached), it is not called and
	// the message stays unmatched.
	UnmatchedResponseHandler UnmatchedResponseHandlerFunc
	// AwaitsPlaintextResponse tells a connection with OSCORE which tokens
	// belong to requests that were sent without protection outside the
	// connection, such as a discovery of a server: a plaintext response with
	// such a token is accepted and passed to UnmatchedResponseHandler, never
	// to a request, a block-wise transfer or an observation of the connection.
	// It must fit in one message: a block of a larger one is refused, as the
	// connection cannot ask for the rest without protection. Any other
	// plaintext response that answers no request is refused, or, unless the
	// plaintext policy is oscore.PlaintextDisabled, passed to
	// UnmatchedResponseHandler.
	// It may be called concurrently. Nil means that there is no such token.
	AwaitsPlaintextResponse             func(token message.Token) bool
	Net                                 string
	GetMID                              GetMIDFunc
	Handler                             HandlerFunc
	Dialer                              *net.Dialer
	TransmissionNStart                  uint32
	TransmissionAcknowledgeTimeout      time.Duration
	TransmissionAcknowledgeRandomFactor float64
	TransmissionMaxRetransmit           uint32
	CloseSocket                         bool
	MTU                                 uint16
	// MaxPendingMessages limits in-flight duplicate suppression per connection.
	// Zero disables in-flight tracking.
	MaxPendingMessages uint32
	// ResponseMessageCacheMaxEntries limits the responses retained per
	// connection to answer duplicate requests (RFC 7252 §4.5). Zero selects
	// DefaultResponseMessageCacheMaxEntries (1024): unlike MaxPendingMessages,
	// zero neither disables the cache nor removes the limit. The cache is
	// keyed by 16-bit message ID, so 65536 or more (196608 with OSCORE) never
	// evicts. When full, the response that expires first is evicted and its
	// message ID remembered for most of its lifetime, so a late duplicate
	// is not processed again. The limit counts responses, not bytes. With
	// OSCORE it also limits the records that recognize duplicates of protected
	// messages. See docs/udp/udp.md.
	ResponseMessageCacheMaxEntries uint32
	// LegacyACKBlock2Continuation is off by default; see
	// options.WithLegacyACKBlock2Continuation.
	LegacyACKBlock2Continuation bool
	// MessageIDReuse is off by default; see options.WithMessageIDReuse.
	MessageIDReuse bool
	// QBlockwiseMode is Disabled by default. QBlockwiseSecure is set by the DTLS
	// client integration and must not be set for a plain UDP transport.
	QBlockwiseMode   blockwise.QBlockwiseMode
	QBlockwiseConfig blockwise.QBlockwiseConfig
	QBlockwiseSecure bool
	// HandshakeTimeout bounds the lazy DTLS handshake of a client connection;
	// nonpositive values disable it. A plain UDP connection ignores it.
	HandshakeTimeout time.Duration
}
