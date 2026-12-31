// Package plaintextresponse gives a UDP or DTLS client connection with OSCORE
// plaintext responses in tests, at the points where the token of a protected
// request has no exchange.
package plaintextresponse

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

// Payload is the payload of every plaintext response of an Injector.
const Payload = "plaintext"

// markOption is an elective option that tells the plaintext responses from
// those of the server.
const markOption message.OptionID = 65000

const handledTimeout = 5 * time.Second

// Injector follows every response that a client connection received with a
// plaintext response with the same token. OSCORE has verified the received
// one by then, unless Outer Block-wise reassembles it first, but it is
// delivered only after the plaintext one was refused or handled.
type Injector struct {
	// Options are added to the plaintext responses. They must have IDs lower
	// than 65000.
	Options message.Options
	// ReplaceContext makes Process give every message the context of the
	// connection before it is handled.
	ReplaceContext bool

	sent    atomic.Int32
	refused atomic.Int32
	mu      sync.Mutex
	waiting map[int32]chan struct{}
}

// Sent returns how many plaintext responses the connection got.
func (i *Injector) Sent() int32 { return i.sent.Load() }

// Refused returns how many of them the connection refused.
func (i *Injector) Refused() int32 { return i.refused.Load() }

// Errors is the error handler of the connection.
func (i *Injector) Errors(err error) {
	if errors.Is(err, oscore.ErrOSCORERequired) {
		i.refused.Add(1)
	}
}

// Datagram returns a plaintext response with token and message ID mid.
func (i *Injector) Datagram(token message.Token, mid int32) ([]byte, error) {
	response := message.Message{
		Code: codes.Content, Type: message.NonConfirmable, MessageID: mid, Token: token,
		Options: append(append(message.Options{}, i.Options...), message.Option{ID: markOption, Value: []byte{1}}),
		Payload: []byte(Payload),
	}
	size, err := coder.DefaultCoder.Size(response)
	if err != nil {
		return nil, err
	}
	datagram := make([]byte, size)
	n, err := coder.DefaultCoder.Encode(response, datagram)
	return datagram[:n], err
}

// Process is the function that processes the received messages of the
// connection, see options.WithProcessReceivedMessageFunc.
func (i *Injector) Process(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
	if i.ReplaceContext {
		req.SetContext(cc.Context())
	}
	if !codes.IsResponseClassCode(req.Code()) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		return
	}
	if req.HasOption(markOption) {
		mid := req.MessageID()
		cc.ProcessReceivedMessageWithHandler(req, handler)
		i.mu.Lock()
		handled := i.waiting[mid]
		i.mu.Unlock()
		if handled != nil {
			close(handled)
		}
		return
	}
	handled := i.inject(cc, req)
	if handled == nil {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		return
	}
	// The plaintext response was accepted and waits in the queue: it is
	// handled once this function returns.
	go func() {
		select {
		case <-handled:
		case <-time.After(handledTimeout):
		}
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}()
}

// inject gives cc a plaintext response with the token of req. It returns nil
// when it was refused, or else a channel that is closed once it was handled.
func (i *Injector) inject(cc *client.Conn, req *pool.Message) <-chan struct{} {
	i.mu.Lock()
	defer i.mu.Unlock()
	mid := cc.GetMessageID()
	datagram, err := i.Datagram(req.Token(), mid)
	if err != nil {
		panic(err)
	}
	if i.waiting == nil {
		i.waiting = make(map[int32]chan struct{})
	}
	handled := make(chan struct{})
	i.waiting[mid] = handled
	refused := i.refused.Load()
	i.sent.Add(1)
	if err = cc.Process(nil, datagram); err != nil || i.refused.Load() != refused {
		delete(i.waiting, mid)
		return nil
	}
	return handled
}
