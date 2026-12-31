package config

import (
	"context"
	"fmt"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
)

type (
	ErrorFunc = func(error)
	// DebugFunc receives a printf-style format string and its arguments for
	// protocol diagnostic messages.
	DebugFunc                                           = func(format string, args ...any)
	HandlerFunc[C responsewriter.Client]                func(w *responsewriter.ResponseWriter[C], r *pool.Message)
	ProcessReceivedMessageFunc[C responsewriter.Client] func(req *pool.Message, cc C, handler HandlerFunc[C])
)

type Common[C responsewriter.Client] struct {
	LimitClientParallelRequests               int64
	LimitClientEndpointParallelRequests       int64
	Ctx                                       context.Context
	Errors                                    ErrorFunc
	Debug                                     DebugFunc
	PeriodicRunner                            periodic.Func
	MessagePool                               *pool.Pool
	GetToken                                  client.GetTokenFunc
	MaxMessageSize                            uint32
	BlockwiseTransferTimeout                  time.Duration
	BlockwiseReceivingMessagesCacheMaxEntries int
	// BlockwiseSendingMessagesCacheMaxEntries limits the outgoing block-wise
	// transfers per connection that a peer can make it keep: responses whose
	// remaining blocks the peer may still request, FETCH notifications and
	// requests that retrieve the rest of a notification. It bounds their
	// number, not their size. NewCommon sets
	// blockwise.DefaultSendingMessagesCacheMaxEntries; zero or negative means
	// unlimited. See options.WithBlockwiseSendingMessagesCacheMaxEntries.
	BlockwiseSendingMessagesCacheMaxEntries int
	// BlockwiseMaxReceiveBodySize limits the total incoming Block1 body size.
	// A nonpositive value disables the classic Block1 limit; Q-Block1 retains
	// its own default.
	BlockwiseMaxReceiveBodySize int64
	// BlockwiseMaxReceiveResponseBodySize limits the total size of a response
	// or a notification received in Block2 blocks. A nonpositive value
	// disables the limit. See options.WithBlockwiseMaxReceiveResponseBodySize.
	BlockwiseMaxReceiveResponseBodySize int64
	// BlockwiseRequireBlock2ETag makes a 2.05 response received in Block2
	// blocks carry an ETag in every block but the last. Without it, blocks
	// that consistently carry no ETag are accepted. See
	// options.WithBlockwiseRequireBlock2ETag.
	BlockwiseRequireBlock2ETag                    bool
	BlockwiseSZX                                  blockwise.SZX
	BlockwiseEnable                               bool
	ProcessReceivedMessage                        ProcessReceivedMessageFunc[C]
	ReceivedMessageQueueSize                      int
	OSCORE                                        *oscore.Processor
	OSCOREProxy                                   bool
	OSCOREErrorResponses                          bool
	OSCOREOuterBlockwise                          bool
	OSCOREOuterBlockwiseMaxReassembledPayloadSize uint32
	// OSCOREMaxObservations limits the protected observations that a peer can
	// register on one connection. NewCommon sets DefaultOSCOREMaxObservations;
	// zero or negative means unlimited. See options.WithOSCOREMaxObservations.
	OSCOREMaxObservations int
}

// DefaultOSCOREMaxObservations is the default maximum number of protected
// observations that a peer can register on one connection.
const DefaultOSCOREMaxObservations = 4096

// DefaultBlockwiseMaxReceiveBodySize is the default maximum incoming Block1
// body size, the same as the Q-Block default.
const DefaultBlockwiseMaxReceiveBodySize int64 = qblock.DefaultMaxBodySize

// DefaultBlockwiseMaxReceiveResponseBodySize is the default maximum size of a
// response received in Block2 blocks, the same as the Q-Block default.
const DefaultBlockwiseMaxReceiveResponseBodySize int64 = qblock.DefaultMaxBodySize

func NewCommon[C responsewriter.Client]() Common[C] {
	return Common[C]{
		Ctx:            context.Background(),
		MaxMessageSize: 64 * 1024,
		OSCOREOuterBlockwiseMaxReassembledPayloadSize: oscore.MaxUnfragmentedSize,
		OSCOREMaxObservations:                         DefaultOSCOREMaxObservations,
		Errors: func(err error) {
			fmt.Println(err)
		},
		BlockwiseSZX:             blockwise.SZX1024,
		BlockwiseEnable:          true,
		BlockwiseTransferTimeout: time.Second * 3,
		BlockwiseReceivingMessagesCacheMaxEntries: blockwise.DefaultReceivingMessagesCacheMaxEntries,
		BlockwiseMaxReceiveBodySize:               DefaultBlockwiseMaxReceiveBodySize,
		BlockwiseMaxReceiveResponseBodySize:       DefaultBlockwiseMaxReceiveResponseBodySize,
		BlockwiseSendingMessagesCacheMaxEntries:   blockwise.DefaultSendingMessagesCacheMaxEntries,
		PeriodicRunner: func(f func(now time.Time) bool) {
			go func() {
				for f(time.Now()) {
					time.Sleep(4 * time.Second)
				}
			}()
		},
		MessagePool:                         pool.New(1024, 2048),
		GetToken:                            message.GetToken,
		LimitClientParallelRequests:         1,
		LimitClientEndpointParallelRequests: 1,
		ReceivedMessageQueueSize:            16,
	}
}
