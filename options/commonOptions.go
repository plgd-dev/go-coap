package options

import (
	"context"
	"fmt"
	"net"
	"time"

	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	tcpClient "github.com/plgd-dev/go-coap/v3/tcp/client"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
)

type (
	ErrorFunc = config.ErrorFunc
	// DebugFunc receives printf-style protocol diagnostic messages.
	DebugFunc = config.DebugFunc
)

// DebugOpt configures a diagnostic message callback.
type DebugOpt struct {
	debug DebugFunc
}

func (o DebugOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.Debug = o.debug
}

func (o DebugOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.Debug = o.debug
}

func (o DebugOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.Debug = o.debug
}

func (o DebugOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.Debug = o.debug
}

func (o DebugOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.Debug = o.debug
}

// WithDebug enables protocol diagnostics through the supplied printf-style
// callback. Diagnostics are currently emitted by UDP clients and servers and
// DTLS servers. TCP and TLS clients and servers accept this option but ignore it.
func WithDebug(debug DebugFunc) DebugOpt {
	return DebugOpt{debug: debug}
}

// ServerWriteTimeoutOpt configures a server connection write timeout.
type ServerWriteTimeoutOpt struct {
	timeout time.Duration
}

func (o ServerWriteTimeoutOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.WriteTimeout = o.timeout
}

func (o ServerWriteTimeoutOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.WriteTimeout = o.timeout
}

func (o ServerWriteTimeoutOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.WriteTimeout = o.timeout
}

// WithServerWriteTimeout sets the maximum duration of a server network write.
// Nonpositive values disable the timeout; the default is five seconds.
// For DTLS, it bounds waiting for the write gate but cannot interrupt a write
// already in progress on the shared UDP socket. For TCP and TLS, it bounds
// waiting for the write gate and the handshake, and then the write itself from
// its start, so one message may take up to twice the timeout in all.
func WithServerWriteTimeout(timeout time.Duration) ServerWriteTimeoutOpt {
	return ServerWriteTimeoutOpt{timeout: timeout}
}

// OSCOREOpt applies an OSCORE processor to client or server configuration.
type OSCOREOpt struct {
	processor *oscore.Processor
}

func (o OSCOREOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.OSCORE = o.processor
}

func (o OSCOREOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.OSCORE = o.processor
}

func (o OSCOREOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.OSCORE = o.processor
}

func (o OSCOREOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.OSCORE = o.processor
}

func (o OSCOREOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.OSCORE = o.processor
}

// WithOSCORE configures a pre-established OSCORE processor.
func WithOSCORE(processor *oscore.Processor) OSCOREOpt {
	return OSCOREOpt{processor: processor}
}

type OSCOREExchangeTimeoutOpt struct {
	timeout time.Duration
}

func (o OSCOREExchangeTimeoutOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.OSCOREExchangeTimeout = o.timeout
}

// WithOSCOREExchangeTimeout configures the expiry backstop for TCP OSCORE
// exchanges. Standalone writes use a 247-second backstop when timeout is zero;
// live Do and Observe consumers retain their exchanges for the consumer
// lifetime. A positive timeout overrides the backstop.
func WithOSCOREExchangeTimeout(timeout time.Duration) OSCOREExchangeTimeoutOpt {
	return OSCOREExchangeTimeoutOpt{timeout: timeout}
}

// OSCOREErrorResponsesOpt enables empty, unprotected OSCORE processing-error
// responses on server endpoints.
type OSCOREErrorResponsesOpt struct{}

func (OSCOREErrorResponsesOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.OSCOREErrorResponses = true
}

func (OSCOREErrorResponsesOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.OSCOREErrorResponses = true
}

func (OSCOREErrorResponsesOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.OSCOREErrorResponses = true
}

// WithOSCOREErrorResponses enables unprotected 4.00, 4.01, or 4.02 responses
// to ordinary OSCORE processing failures. These responses are disabled by
// default. Required protected Echo recovery challenges are sent independently.
func WithOSCOREErrorResponses() OSCOREErrorResponsesOpt {
	return OSCOREErrorResponsesOpt{}
}

// OSCOREOuterBlockwiseOpt enables Outer Blockwise fragmentation and
// reassembly for OSCORE messages over UDP and DTLS.
type OSCOREOuterBlockwiseOpt struct{}

func (OSCOREOuterBlockwiseOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.OSCOREOuterBlockwise = true
}

func (OSCOREOuterBlockwiseOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.OSCOREOuterBlockwise = true
}

func (OSCOREOuterBlockwiseOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.OSCOREOuterBlockwise = true
}

// WithOSCOREOuterBlockwise enables hop-by-hop fragmentation of complete
// OSCORE envelopes. Inner Blockwise remains the default when this option is
// not set. Requires OSCORE processing (or OSCORE proxy mode) and Blockwise.
func WithOSCOREOuterBlockwise() OSCOREOuterBlockwiseOpt {
	return OSCOREOuterBlockwiseOpt{}
}

// OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt sets the maximum reassembled
// payload size for Outer Blockwise messages carrying the OSCORE option.
type OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt struct {
	size uint32
}

func (o OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = o.size
}

func (o OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = o.size
}

func (o OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = o.size
}

// WithOSCOREOuterBlockwiseMaxReassembledPayloadSize sets the maximum reassembled
// payload size for Outer Blockwise messages carrying the OSCORE option over UDP
// and DTLS. Plaintext Blockwise transfers are unaffected. A size of 0 uses the
// default of 65,536 bytes. For a response, WithBlockwiseMaxReceiveResponseBodySize
// applies too, and the lower limit wins. Enable Outer Blockwise separately with
// WithOSCOREOuterBlockwise.
func WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(size uint32) OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt {
	return OSCOREOuterBlockwiseMaxReassembledPayloadSizeOpt{size: size}
}

// OSCOREMaxObservationsOpt limits the protected observations of a connection.
type OSCOREMaxObservationsOpt struct {
	maxObservations int
}

func (o OSCOREMaxObservationsOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.OSCOREMaxObservations = o.maxObservations
}

func (o OSCOREMaxObservationsOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.OSCOREMaxObservations = o.maxObservations
}

func (o OSCOREMaxObservationsOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.OSCOREMaxObservations = o.maxObservations
}

func (o OSCOREMaxObservationsOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.OSCOREMaxObservations = o.maxObservations
}

func (o OSCOREMaxObservationsOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.OSCOREMaxObservations = o.maxObservations
}

// WithOSCOREMaxObservations limits the observations protected with OSCORE that
// a peer can register on one connection (default:
// config.DefaultOSCOREMaxObservations, 4096). A zero or negative value means
// unlimited. The limit is per connection, also when several OSCORE identities
// share it.
//
// The response to a registration over the limit is sent without Observe, so the
// client knows that it does not observe, and the error callback is called. A
// registration that refreshes an observation is still accepted.
//
// The limit is approximate: registrations answered at the same time may each
// take the last place, so that the connection keeps at most as many more
// observations as it answers registrations at once. A registration that was
// accepted stays so when its answer is not sent, also if another one takes its
// place until it is answered again: that adds at most as many observations as
// there are waiting requests.
func WithOSCOREMaxObservations(maxObservations int) OSCOREMaxObservationsOpt {
	return OSCOREMaxObservationsOpt{maxObservations: maxObservations}
}

// OSCOREProxyOpt enables opaque OSCORE option forwarding on UDP, DTLS and TCP server endpoints.
// The configured handler must validate and forward protected messages.
type OSCOREProxyOpt struct{}

func (OSCOREProxyOpt) UDPServerApply(cfg *udpServer.Config)   { cfg.OSCOREProxy = true }
func (OSCOREProxyOpt) DTLSServerApply(cfg *dtlsServer.Config) { cfg.OSCOREProxy = true }
func (OSCOREProxyOpt) TCPServerApply(cfg *tcpServer.Config)   { cfg.OSCOREProxy = true }

// WithOSCOREProxy allows OSCORE to reach the application handler without
// decryption. Use only with a handler that validates and forwards OSCORE
// messages; this option does not itself provide proxy behavior.
func WithOSCOREProxy() OSCOREProxyOpt {
	return OSCOREProxyOpt{}
}

type Handler interface {
	tcpClient.HandlerFunc | udpClient.HandlerFunc
}

// HandlerFuncOpt handler function option.
type HandlerFuncOpt[H Handler] struct {
	h H
}

func panicForInvalidHandlerFunc(t, exp any) {
	panic(fmt.Errorf("invalid HandlerFunc type %T, expected %T", t, exp))
}

func (o HandlerFuncOpt[H]) TCPServerApply(cfg *tcpServer.Config) {
	switch v := any(o.h).(type) {
	case tcpClient.HandlerFunc:
		cfg.Handler = v
	default:
		var exp tcpClient.HandlerFunc
		panicForInvalidHandlerFunc(v, exp)
	}
}

func (o HandlerFuncOpt[H]) TCPClientApply(cfg *tcpClient.Config) {
	switch v := any(o.h).(type) {
	case tcpClient.HandlerFunc:
		cfg.Handler = v
	default:
		var exp tcpClient.HandlerFunc
		panicForInvalidHandlerFunc(v, exp)
	}
}

func (o HandlerFuncOpt[H]) UDPServerApply(cfg *udpServer.Config) {
	switch v := any(o.h).(type) {
	case udpClient.HandlerFunc:
		cfg.Handler = v
	default:
		var exp udpClient.HandlerFunc
		panicForInvalidHandlerFunc(v, exp)
	}
}

func (o HandlerFuncOpt[H]) DTLSServerApply(cfg *dtlsServer.Config) {
	switch v := any(o.h).(type) {
	case udpClient.HandlerFunc:
		cfg.Handler = v
	default:
		var exp udpClient.HandlerFunc
		panicForInvalidHandlerFunc(v, exp)
	}
}

func (o HandlerFuncOpt[H]) UDPClientApply(cfg *udpClient.Config) {
	switch v := any(o.h).(type) {
	case udpClient.HandlerFunc:
		cfg.Handler = v
	default:
		var t udpClient.HandlerFunc
		panicForInvalidHandlerFunc(v, t)
	}
}

// WithHandlerFunc set handle for handling request's.
func WithHandlerFunc[H Handler](h H) HandlerFuncOpt[H] {
	return HandlerFuncOpt[H]{h: h}
}

// HandlerFuncOpt handler function option.
type MuxHandlerOpt struct {
	m mux.Handler
}

func (o MuxHandlerOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.Handler = mux.ToHandler[*tcpClient.Conn](o.m)
}

func (o MuxHandlerOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.Handler = mux.ToHandler[*tcpClient.Conn](o.m)
}

func (o MuxHandlerOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.Handler = mux.ToHandler[*udpClient.Conn](o.m)
}

func (o MuxHandlerOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.Handler = mux.ToHandler[*udpClient.Conn](o.m)
}

func (o MuxHandlerOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.Handler = mux.ToHandler[*udpClient.Conn](o.m)
}

// WithMux sets multiplexer for handle requests.
func WithMux(m mux.Handler) MuxHandlerOpt {
	return MuxHandlerOpt{
		m: m,
	}
}

// ContextOpt handler function option.
type ContextOpt struct {
	ctx context.Context
}

func (o ContextOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.Ctx = o.ctx
}

func (o ContextOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.Ctx = o.ctx
}

func (o ContextOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.Ctx = o.ctx
}

func (o ContextOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.Ctx = o.ctx
}

func (o ContextOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.Ctx = o.ctx
}

// WithContext sets parent context of server. Cancelling it while the server
// serves stops the server as its Stop does: Serve closes the listener and the
// connections and returns.
func WithContext(ctx context.Context) ContextOpt {
	return ContextOpt{ctx: ctx}
}

// MaxMessageSizeOpt handler function option.
type MaxMessageSizeOpt struct {
	maxMessageSize uint32
}

func (o MaxMessageSizeOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.MaxMessageSize = o.maxMessageSize
}

func (o MaxMessageSizeOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.MaxMessageSize = o.maxMessageSize
}

func (o MaxMessageSizeOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MaxMessageSize = o.maxMessageSize
}

func (o MaxMessageSizeOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MaxMessageSize = o.maxMessageSize
}

func (o MaxMessageSizeOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.MaxMessageSize = o.maxMessageSize
}

// WithMaxMessageSize limit size of processed message.
//
// A DTLS connection, like a UDP client connection, reads at most MTU bytes of a
// datagram (see WithMTU) and drops and reports a larger one, so a limit above
// the MTU does not apply to the datagrams it receives. A received datagram
// over the limit is dropped and reported to the errors callback; a DTLS
// connection rejects a confirmable one with a Reset and goes on.
func WithMaxMessageSize(maxMessageSize uint32) MaxMessageSizeOpt {
	return MaxMessageSizeOpt{maxMessageSize: maxMessageSize}
}

// ErrorsOpt errors option.
type ErrorsOpt struct {
	errors ErrorFunc
}

func (o ErrorsOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.Errors = o.errors
}

func (o ErrorsOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.Errors = o.errors
}

func (o ErrorsOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.Errors = o.errors
}

func (o ErrorsOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.Errors = o.errors
}

func (o ErrorsOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.Errors = o.errors
}

// WithErrors set function for logging error. Servers and connections call it
// from their own goroutines, including those that Serve and connection
// shutdown wait for, so it must not block on Serve returning, on Stop or on
// OnClose callbacks. UDP and DTLS servers call it synchronously from the loop
// that reads datagrams, for example to report dropped ones, and TCP and DTLS
// servers from the loop that accepts connections, to report accept errors, so
// it should return quickly.
func WithErrors(errors ErrorFunc) ErrorsOpt {
	return ErrorsOpt{errors: errors}
}

// ProcessReceivedMessageOpt gopool option.
type ProcessReceivedMessageOpt[C responsewriter.Client] struct {
	ProcessReceivedMessageFunc config.ProcessReceivedMessageFunc[C]
}

func panicForInvalidProcessReceivedMessageFunc(t, exp any) {
	panic(fmt.Errorf("invalid ProcessReceivedMessageFunc type %T, expected %T", t, exp))
}

func (o ProcessReceivedMessageOpt[C]) TCPServerApply(cfg *tcpServer.Config) {
	switch v := any(o.ProcessReceivedMessageFunc).(type) {
	case config.ProcessReceivedMessageFunc[*tcpClient.Conn]:
		cfg.ProcessReceivedMessage = v
	default:
		var t config.ProcessReceivedMessageFunc[*tcpClient.Conn]
		panicForInvalidProcessReceivedMessageFunc(v, t)
	}
}

func (o ProcessReceivedMessageOpt[C]) TCPClientApply(cfg *tcpClient.Config) {
	switch v := any(o.ProcessReceivedMessageFunc).(type) {
	case config.ProcessReceivedMessageFunc[*tcpClient.Conn]:
		cfg.ProcessReceivedMessage = v
	default:
		var t config.ProcessReceivedMessageFunc[*tcpClient.Conn]
		panicForInvalidProcessReceivedMessageFunc(v, t)
	}
}

func (o ProcessReceivedMessageOpt[C]) UDPServerApply(cfg *udpServer.Config) {
	switch v := any(o.ProcessReceivedMessageFunc).(type) {
	case config.ProcessReceivedMessageFunc[*udpClient.Conn]:
		cfg.ProcessReceivedMessage = v
	default:
		var t config.ProcessReceivedMessageFunc[*udpClient.Conn]
		panicForInvalidProcessReceivedMessageFunc(v, t)
	}
}

func (o ProcessReceivedMessageOpt[C]) DTLSServerApply(cfg *dtlsServer.Config) {
	switch v := any(o.ProcessReceivedMessageFunc).(type) {
	case config.ProcessReceivedMessageFunc[*udpClient.Conn]:
		cfg.ProcessReceivedMessage = v
	default:
		var t config.ProcessReceivedMessageFunc[*udpClient.Conn]
		panicForInvalidProcessReceivedMessageFunc(v, t)
	}
}

func (o ProcessReceivedMessageOpt[C]) UDPClientApply(cfg *udpClient.Config) {
	switch v := any(o.ProcessReceivedMessageFunc).(type) {
	case config.ProcessReceivedMessageFunc[*udpClient.Conn]:
		cfg.ProcessReceivedMessage = v
	default:
		var t config.ProcessReceivedMessageFunc[*udpClient.Conn]
		panicForInvalidProcessReceivedMessageFunc(v, t)
	}
}

// WithProcessReceivedMessageFunc sets the function that dispatches received
// messages to the handler. A function that hands a message to another goroutine
// must call the connection's ProcessReceivedMessageWithHandler there: connection
// shutdown waits for handlers run that way before running OnClose callbacks.
// Shutdown stops received message processing after Done is closed; from then on
// ProcessReceivedMessageWithHandler releases the message without calling the
// handler, unless a call of this function or another handler is still running,
// as it may be waiting for it. So a handler may still run after Done is closed,
// but none starts once OnClose callbacks have started. Messages not passed to
// this function yet when the connection closes are released without calling it.
// Shutdown does not wait for other work that the function starts. A hijacked
// message is left to its owner, whether the handler is called or not.
//
// The handler passed to the function is valid only for the message passed with
// it: do not keep it for another message.
//
// UDP, DTLS, TCP and TLS connections all apply the function to the messages of
// the application: requests, responses, Observe notifications and block-wise
// transfers, after OSCORE has unprotected them. Transport messages bypass it:
// on UDP and DTLS a CoAP ping and its reply, and on TCP and TLS the signals of
// RFC 8323 section 5 (CSM, Ping, Pong, Release and Abort). On TCP and TLS the
// function runs on a goroutine that takes messages from the queue of
// received messages (see WithReceivedMessageQueueSize): a function that blocks
// fills the queue, and then the socket is not read, signals included.
//
// The function may give the message another context: the connection restores
// what it stored in the context of the received message, such as that OSCORE
// verified it, for the message itself and for a copy made with Clone. A request
// that the function builds in another way must have a context derived from that
// of the received one. Otherwise nothing tells that the received request was
// protected: a connection that accepts only protected requests drops the built
// one and reports it, any other handles it as a plaintext request.
func WithProcessReceivedMessageFunc[C responsewriter.Client](processReceivedMessageFunc config.ProcessReceivedMessageFunc[C]) ProcessReceivedMessageOpt[C] {
	return ProcessReceivedMessageOpt[C]{ProcessReceivedMessageFunc: processReceivedMessageFunc}
}

type (
	UDPOnInactive = func(cc *udpClient.Conn)
	TCPOnInactive = func(cc *tcpClient.Conn)
)

type OnInactiveFunc interface {
	UDPOnInactive | TCPOnInactive
}

func panicForInvalidOnInactiveFunc(t, exp any) {
	panic(fmt.Errorf("invalid OnInactiveFunc type %T, expected %T", t, exp))
}

// KeepAliveOpt keepalive option.
type KeepAliveOpt[C OnInactiveFunc] struct {
	timeout    time.Duration
	onInactive C
	maxRetries uint32
}

func (o KeepAliveOpt[C]) toTCPCreateInactivityMonitor(onInactive TCPOnInactive) func() tcpClient.InactivityMonitor {
	return func() tcpClient.InactivityMonitor {
		keepalive := inactivity.NewKeepAlive(o.maxRetries, onInactive, func(cc *tcpClient.Conn, receivePong func()) (func(), error) {
			return cc.AsyncPing(receivePong)
		})
		return inactivity.New(o.timeout/time.Duration(o.maxRetries+1), keepalive.OnInactive)
	}
}

func (o KeepAliveOpt[C]) toUDPCreateInactivityMonitor(onInactive UDPOnInactive) func() udpClient.InactivityMonitor {
	return func() udpClient.InactivityMonitor {
		keepalive := inactivity.NewKeepAlive(o.maxRetries, onInactive, func(cc *udpClient.Conn, receivePong func()) (func(), error) {
			return cc.AsyncPing(receivePong)
		})
		return inactivity.New(o.timeout/time.Duration(o.maxRetries+1), keepalive.OnInactive)
	}
}

func (o KeepAliveOpt[C]) TCPServerApply(cfg *tcpServer.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case TCPOnInactive:
		cfg.CreateInactivityMonitor = o.toTCPCreateInactivityMonitor(onInactive)
	default:
		var t TCPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o KeepAliveOpt[C]) TCPClientApply(cfg *tcpClient.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case TCPOnInactive:
		cfg.CreateInactivityMonitor = o.toTCPCreateInactivityMonitor(onInactive)
	default:
		var t TCPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o KeepAliveOpt[C]) UDPServerApply(cfg *udpServer.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case UDPOnInactive:
		cfg.CreateInactivityMonitor = o.toUDPCreateInactivityMonitor(onInactive)
	default:
		var t UDPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o KeepAliveOpt[C]) DTLSServerApply(cfg *dtlsServer.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case UDPOnInactive:
		cfg.CreateInactivityMonitor = o.toUDPCreateInactivityMonitor(onInactive)
	default:
		var t UDPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o KeepAliveOpt[C]) UDPClientApply(cfg *udpClient.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case UDPOnInactive:
		cfg.CreateInactivityMonitor = o.toUDPCreateInactivityMonitor(onInactive)
	default:
		var t UDPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

// WithKeepAlive monitoring's client connection's.
func WithKeepAlive[C OnInactiveFunc](maxRetries uint32, timeout time.Duration, onInactive C) KeepAliveOpt[C] {
	return KeepAliveOpt[C]{
		maxRetries: maxRetries,
		timeout:    timeout,
		onInactive: onInactive,
	}
}

// InactivityMonitorOpt notifies when a connection was inactive for a given duration.
type InactivityMonitorOpt[C OnInactiveFunc] struct {
	duration   time.Duration
	onInactive C
}

func (o InactivityMonitorOpt[C]) toTCPCreateInactivityMonitor(onInactive TCPOnInactive) func() tcpClient.InactivityMonitor {
	return func() tcpClient.InactivityMonitor {
		return inactivity.New(o.duration, onInactive)
	}
}

func (o InactivityMonitorOpt[C]) toUDPCreateInactivityMonitor(onInactive UDPOnInactive) func() udpClient.InactivityMonitor {
	return func() udpClient.InactivityMonitor {
		return inactivity.New(o.duration, onInactive)
	}
}

func (o InactivityMonitorOpt[C]) TCPServerApply(cfg *tcpServer.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case TCPOnInactive:
		cfg.CreateInactivityMonitor = o.toTCPCreateInactivityMonitor(onInactive)
	default:
		var t TCPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o InactivityMonitorOpt[C]) TCPClientApply(cfg *tcpClient.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case TCPOnInactive:
		cfg.CreateInactivityMonitor = o.toTCPCreateInactivityMonitor(onInactive)
	default:
		var t TCPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o InactivityMonitorOpt[C]) UDPServerApply(cfg *udpServer.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case UDPOnInactive:
		cfg.CreateInactivityMonitor = o.toUDPCreateInactivityMonitor(onInactive)
	default:
		var t UDPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o InactivityMonitorOpt[C]) DTLSServerApply(cfg *dtlsServer.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case UDPOnInactive:
		cfg.CreateInactivityMonitor = o.toUDPCreateInactivityMonitor(onInactive)
	default:
		var t UDPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

func (o InactivityMonitorOpt[C]) UDPClientApply(cfg *udpClient.Config) {
	switch onInactive := any(o.onInactive).(type) {
	case UDPOnInactive:
		cfg.CreateInactivityMonitor = o.toUDPCreateInactivityMonitor(onInactive)
	default:
		var t UDPOnInactive
		panicForInvalidOnInactiveFunc(onInactive, t)
	}
}

// WithInactivityMonitor set deadline's for read operations over client connection.
func WithInactivityMonitor[C OnInactiveFunc](duration time.Duration, onInactive C) InactivityMonitorOpt[C] {
	return InactivityMonitorOpt[C]{
		duration:   duration,
		onInactive: onInactive,
	}
}

// NetOpt network option.
type NetOpt struct {
	net string
}

func (o NetOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.Net = o.net
}

func (o NetOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.Net = o.net
}

// WithNetwork define's tcp version (udp4, udp6, tcp) for client.
func WithNetwork(net string) NetOpt {
	return NetOpt{net: net}
}

// PeriodicRunnerOpt function which is executed in every ticks
type PeriodicRunnerOpt struct {
	periodicRunner periodic.Func
}

func (o PeriodicRunnerOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.PeriodicRunner = o.periodicRunner
}

func (o PeriodicRunnerOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.PeriodicRunner = o.periodicRunner
}

func (o PeriodicRunnerOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.PeriodicRunner = o.periodicRunner
}

func (o PeriodicRunnerOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.PeriodicRunner = o.periodicRunner
}

func (o PeriodicRunnerOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.PeriodicRunner = o.periodicRunner
}

// WithPeriodicRunner sets the runner used for periodic connection maintenance.
// UDP server cache expiry depends on this runner, even while the peer is
// sending traffic. Retransmissions of Confirmable messages follow their own ACK
// timeout when it is positive; the runner then only retries those whose write
// failed. Without a positive ACK timeout, the runner makes all of them.
func WithPeriodicRunner(periodicRunner periodic.Func) PeriodicRunnerOpt {
	return PeriodicRunnerOpt{periodicRunner: periodicRunner}
}

// BlockwiseOpt network option.
type BlockwiseOpt struct {
	transferTimeout time.Duration
	enable          bool
	szx             blockwise.SZX
}

func (o BlockwiseOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.BlockwiseEnable = o.enable
	cfg.BlockwiseSZX = o.szx
	cfg.BlockwiseTransferTimeout = o.transferTimeout
}

func (o BlockwiseOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.BlockwiseEnable = o.enable
	cfg.BlockwiseSZX = o.szx
	cfg.BlockwiseTransferTimeout = o.transferTimeout
}

func (o BlockwiseOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.BlockwiseEnable = o.enable
	cfg.BlockwiseSZX = o.szx
	cfg.BlockwiseTransferTimeout = o.transferTimeout
}

func (o BlockwiseOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.BlockwiseEnable = o.enable
	cfg.BlockwiseSZX = o.szx
	cfg.BlockwiseTransferTimeout = o.transferTimeout
}

func (o BlockwiseOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.BlockwiseEnable = o.enable
	cfg.BlockwiseSZX = o.szx
	cfg.BlockwiseTransferTimeout = o.transferTimeout
}

// WithBlockwise configures blockwise transfer behavior. The transferTimeout applies
// to cached transfer state; client-side partial Block2 responses for requests
// without a context deadline are retained until the request call returns.
//
// A 2.05 response sent in blocks gets an ETag computed from its whole body each
// time a transfer starts, unless the handler sets one. Handlers of large bodies
// should set it, for example from the version of the content.
func WithBlockwise(enable bool, szx blockwise.SZX, transferTimeout time.Duration) BlockwiseOpt {
	return BlockwiseOpt{
		enable:          enable,
		szx:             szx,
		transferTimeout: transferTimeout,
	}
}

// BlockwiseMaxReceiveBodySizeOpt sets the maximum total size of an incoming Block1 body.
type BlockwiseMaxReceiveBodySizeOpt struct {
	size int64
}

func (o BlockwiseMaxReceiveBodySizeOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.BlockwiseMaxReceiveBodySize = o.size
}

func (o BlockwiseMaxReceiveBodySizeOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.BlockwiseMaxReceiveBodySize = o.size
}

func (o BlockwiseMaxReceiveBodySizeOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.BlockwiseMaxReceiveBodySize = o.size
}

func (o BlockwiseMaxReceiveBodySizeOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.BlockwiseMaxReceiveBodySize = o.size
}

func (o BlockwiseMaxReceiveBodySizeOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.BlockwiseMaxReceiveBodySize = o.size
}

// WithBlockwiseMaxReceiveBodySize configures the maximum total body size of an
// incoming Block1 transfer. The default configuration (DefaultConfig) uses
// 16 MiB. A nonpositive value disables the classic Block1 limit; Q-Block1
// retains its existing default limit. Q-Block1 bodies are also bounded by the
// per-connection Q-Block retained-body budget (40 MiB, which also charges 96
// bytes of bookkeeping per retained block): a Q-Block1 body is admitted only up
// to 34 MiB, and a 4.13 response advertises a Size1 of at most 34 MiB, or the
// configured limit if it is lower. With a limit above 16 MiB, a large Q-Block1
// upload and a 16 MiB response may not fit in the budget at the same time. The
// limit applies to Block1 requests only; WithBlockwiseMaxReceiveResponseBodySize
// limits Block2 responses.
func WithBlockwiseMaxReceiveBodySize(size int64) BlockwiseMaxReceiveBodySizeOpt {
	return BlockwiseMaxReceiveBodySizeOpt{size: size}
}

// BlockwiseMaxReceiveResponseBodySizeOpt sets the maximum total size of a
// response received in Block2 blocks.
type BlockwiseMaxReceiveResponseBodySizeOpt struct {
	size int64
}

func (o BlockwiseMaxReceiveResponseBodySizeOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.BlockwiseMaxReceiveResponseBodySize = o.size
}

func (o BlockwiseMaxReceiveResponseBodySizeOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.BlockwiseMaxReceiveResponseBodySize = o.size
}

func (o BlockwiseMaxReceiveResponseBodySizeOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.BlockwiseMaxReceiveResponseBodySize = o.size
}

func (o BlockwiseMaxReceiveResponseBodySizeOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.BlockwiseMaxReceiveResponseBodySize = o.size
}

func (o BlockwiseMaxReceiveResponseBodySizeOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.BlockwiseMaxReceiveResponseBodySize = o.size
}

// WithBlockwiseMaxReceiveResponseBodySize configures the maximum total size of
// a response or a notification received in classic Block2 blocks, for a
// request this endpoint sent, whether it is a client or a server. The default
// configuration (DefaultConfig) uses 16 MiB. A block whose payload, at its
// offset, or whose Size2 exceeds the limit is rejected before the next block is
// requested: a request waiting for the response fails with
// blockwise.ErrRequestEntityTooLarge, and a notification is reported to the
// error handler and dropped, but acknowledged, so the observation goes on. A
// Do that sent an Observe registration fails as any request does, and so
// does the Observe method of a connection whose first response is rejected,
// which then ends the observation at the server; a notification over the
// limit that arrives while the rest of an earlier response to the
// registration is still fetched is dropped instead, and that response
// completes the registration, or, if it fails or is not completed in time,
// Observe returns the refusal, joined with the error of the context when that
// ended first. The limit bounds each transfer, not the sum of the transfers of
// a connection, and it also applies to a single block requested
// with an explicit Block2 option: a block whose Size2, or whose offset plus payload,
// exceeds the limit is refused even if only that block was requested, and
// raising the limit for such reads also raises what ordinary Block2 transfers
// of the connection may buffer. With OSCORE Outer Blockwise, the lower of this limit
// and WithOSCOREOuterBlockwiseMaxReassembledPayloadSize applies to responses;
// as their blocks are verified only once reassembled, a refused block is
// reported to the error handler and dropped, and the request goes on waiting,
// until its context ends when no authentic response fits.
// A nonpositive value disables the limit. Q-Block2 responses keep their own
// limit. Use WithBlockwiseMaxReceiveBodySize to limit received Block1
// requests.
func WithBlockwiseMaxReceiveResponseBodySize(size int64) BlockwiseMaxReceiveResponseBodySizeOpt {
	return BlockwiseMaxReceiveResponseBodySizeOpt{size: size}
}

// BlockwiseRequireBlock2ETagOpt makes Block2 responses carry an ETag.
type BlockwiseRequireBlock2ETagOpt struct {
	require bool
}

func (o BlockwiseRequireBlock2ETagOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.BlockwiseRequireBlock2ETag = o.require
}

func (o BlockwiseRequireBlock2ETagOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.BlockwiseRequireBlock2ETag = o.require
}

func (o BlockwiseRequireBlock2ETagOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.BlockwiseRequireBlock2ETag = o.require
}

func (o BlockwiseRequireBlock2ETagOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.BlockwiseRequireBlock2ETag = o.require
}

func (o BlockwiseRequireBlock2ETagOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.BlockwiseRequireBlock2ETag = o.require
}

// WithBlockwiseRequireBlock2ETag configures whether a 2.05 (Content) response
// received in Block2 blocks must carry an ETag in every block but the last.
// By default it need not, as RFC 7959 section 2.4 only recommends the ETag:
// blocks that consistently carry no ETag are assembled, while an ETag that is
// added, removed or changed between blocks is detected either way. Without an
// ETag, blocks of different representations of the resource cannot be told
// apart, so a transfer during which the representation changes may assemble
// parts of both. Requiring the ETag closes that case, at the cost of not
// reading such responses from peers that send no ETag. go-coap peers always
// send one. Q-Block2 requires the ETag regardless (RFC 9177 section 4.4).
func WithBlockwiseRequireBlock2ETag(require bool) BlockwiseRequireBlock2ETagOpt {
	return BlockwiseRequireBlock2ETagOpt{require: require}
}

// BlockwiseReceivingMessagesCacheMaxEntriesOpt network option.
type BlockwiseReceivingMessagesCacheMaxEntriesOpt struct {
	maxEntries int
}

func (o BlockwiseReceivingMessagesCacheMaxEntriesOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.BlockwiseReceivingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseReceivingMessagesCacheMaxEntriesOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.BlockwiseReceivingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseReceivingMessagesCacheMaxEntriesOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.BlockwiseReceivingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseReceivingMessagesCacheMaxEntriesOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.BlockwiseReceivingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseReceivingMessagesCacheMaxEntriesOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.BlockwiseReceivingMessagesCacheMaxEntries = o.maxEntries
}

// WithBlockwiseReceivingMessagesCacheMaxEntries configures max entries for
// in-flight incoming block-wise assemblies per connection, including concurrent
// transfers. Value 0 means unlimited.
func WithBlockwiseReceivingMessagesCacheMaxEntries(maxEntries int) BlockwiseReceivingMessagesCacheMaxEntriesOpt {
	return BlockwiseReceivingMessagesCacheMaxEntriesOpt{maxEntries: maxEntries}
}

// BlockwiseSendingMessagesCacheMaxEntriesOpt network option.
type BlockwiseSendingMessagesCacheMaxEntriesOpt struct {
	maxEntries int
}

func (o BlockwiseSendingMessagesCacheMaxEntriesOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.BlockwiseSendingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseSendingMessagesCacheMaxEntriesOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.BlockwiseSendingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseSendingMessagesCacheMaxEntriesOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.BlockwiseSendingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseSendingMessagesCacheMaxEntriesOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.BlockwiseSendingMessagesCacheMaxEntries = o.maxEntries
}

func (o BlockwiseSendingMessagesCacheMaxEntriesOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.BlockwiseSendingMessagesCacheMaxEntries = o.maxEntries
}

// WithBlockwiseSendingMessagesCacheMaxEntries configures max entries for
// outgoing block-wise transfers per connection that a peer can make it keep:
// responses whose remaining blocks the peer may still request, including FETCH
// Observe registrations and notifications, and requests that retrieve the rest
// of a notification sent in blocks. A zero or negative value means unlimited;
// the default is blockwise.DefaultSendingMessagesCacheMaxEntries. Requests
// that the application sends, with Do or WriteMessage, are neither limited nor
// counted, and Q-Block transfers have their own limits.
//
// When no entry is free, a POST, a PATCH, a DELETE or a FETCH Observe
// registration gets 5.03 Service Unavailable before its handler runs, even if
// its response would fit in one block; for one sent in Block1 blocks, its last
// block is refused and the received blocks are kept, so the client can repeat
// it. Another request is handled: a GET 2.05 response is sent without storing
// its transfer, and any other response that needs more than one block gets
// 5.03 after the handler ran, e.g. after a PUT applied the change.
// WriteMessage fails with blockwise.ErrSendingMessagesCacheFull, sending
// nothing, for a response in more than one block that needs a new entry,
// including a FETCH notification whose observation has no transfer to
// replace, or a final response that would end it, which then goes on; the
// application should send the current state again later. A separate response
// that a handler of such a request writes with the token of the request
// before it returns is stored against the entry reserved for the request; one
// written after the handler returned is limited like any WriteMessage
// response, and the application decides whether to retry it or drop it on
// blockwise.ErrSendingMessagesCacheFull; for a POST or a PATCH, which the
// handler applied, retry it rather than drop it. Write a separate response
// that must not be refused before the handler returns, with the context of
// the request under OSCORE, and size the limit for the separate responses
// expected to be outstanding at once. See
// blockwise.BlockWise.SetSendingMessagesCacheMaxEntries.
//
// The limit bounds the number of transfers, not the memory they take: each
// keeps the whole response, so it is no complete protection against memory
// exhaustion by peers that request large responses.
func WithBlockwiseSendingMessagesCacheMaxEntries(maxEntries int) BlockwiseSendingMessagesCacheMaxEntriesOpt {
	return BlockwiseSendingMessagesCacheMaxEntriesOpt{maxEntries: maxEntries}
}

type OnNewConnFunc interface {
	tcpServer.OnNewConnFunc | udpServer.OnNewConnFunc
}

// OnNewConnOpt network option.
type OnNewConnOpt[F OnNewConnFunc] struct {
	f F
}

func panicForInvalidOnNewConnFunc(t, exp any) {
	panic(fmt.Errorf("invalid OnNewConnFunc type %T, expected %T", t, exp))
}

func (o OnNewConnOpt[F]) UDPServerApply(cfg *udpServer.Config) {
	switch v := any(o.f).(type) {
	case udpServer.OnNewConnFunc:
		cfg.OnNewConn = v
	default:
		var exp udpServer.OnNewConnFunc
		panicForInvalidOnNewConnFunc(v, exp)
	}
}

func (o OnNewConnOpt[F]) DTLSServerApply(cfg *dtlsServer.Config) {
	switch v := any(o.f).(type) {
	case udpServer.OnNewConnFunc:
		cfg.OnNewConn = v
	default:
		var exp udpServer.OnNewConnFunc
		panicForInvalidOnNewConnFunc(v, exp)
	}
}

func (o OnNewConnOpt[F]) TCPServerApply(cfg *tcpServer.Config) {
	switch v := any(o.f).(type) {
	case tcpServer.OnNewConnFunc:
		cfg.OnNewConn = v
	default:
		var exp tcpServer.OnNewConnFunc
		panicForInvalidOnNewConnFunc(v, exp)
	}
}

// WithOnNewConn server's notify about new client connection.
func WithOnNewConn[F OnNewConnFunc](onNewConn F) OnNewConnOpt[F] {
	return OnNewConnOpt[F]{
		f: onNewConn,
	}
}

// WithRequestMonitor
type WithRequestMonitorFunc interface {
	tcpClient.RequestMonitorFunc | udpClient.RequestMonitorFunc
}

// WithRequestMonitorOpt network option.
type WithRequestMonitorOpt[F WithRequestMonitorFunc] struct {
	f F
}

func panicForInvalidWithRequestMonitorFunc(t, exp any) {
	panic(fmt.Errorf("invalid WithRequestMonitorFunc type %T, expected %T", t, exp))
}

func (o WithRequestMonitorOpt[F]) UDPServerApply(cfg *udpServer.Config) {
	switch v := any(o.f).(type) {
	case udpClient.RequestMonitorFunc:
		cfg.RequestMonitor = v
	default:
		var exp udpClient.RequestMonitorFunc
		panicForInvalidWithRequestMonitorFunc(v, exp)
	}
}

func (o WithRequestMonitorOpt[F]) DTLSServerApply(cfg *dtlsServer.Config) {
	switch v := any(o.f).(type) {
	case udpClient.RequestMonitorFunc:
		cfg.RequestMonitor = v
	default:
		var exp udpClient.RequestMonitorFunc
		panicForInvalidWithRequestMonitorFunc(v, exp)
	}
}

func (o WithRequestMonitorOpt[F]) TCPServerApply(cfg *tcpServer.Config) {
	switch v := any(o.f).(type) {
	case tcpClient.RequestMonitorFunc:
		cfg.RequestMonitor = v
	default:
		var exp tcpClient.RequestMonitorFunc
		panicForInvalidWithRequestMonitorFunc(v, exp)
	}
}

func (o WithRequestMonitorOpt[F]) UDPClientApply(cfg *udpClient.Config) {
	switch v := any(o.f).(type) {
	case udpClient.RequestMonitorFunc:
		cfg.RequestMonitor = v
	default:
		var exp udpClient.RequestMonitorFunc
		panicForInvalidWithRequestMonitorFunc(v, exp)
	}
}

// WithRequestMonitor enables request monitoring for the connection.
//
// It is called for each CoAP message received from the peer before it is
// processed, after the message has been parsed and, if it is a protected
// request, OSCORE has unprotected it. In OSCORE proxy mode, and for a block of
// an OSCORE Outer Block-wise transfer, the monitor sees the protected outer
// message instead. This includes a request that is then rejected because it
// carries an unrecognized critical option (RFC 7252, section 5.4.1): the
// monitor runs before the 4.02 Bad Option response is produced. Earlier
// versions rejected such a request without calling the monitor. Messages that
// the connection disposes of earlier, such as malformed messages or protected
// messages that OSCORE processing rejects, never reach it; see
// udp/client.WithRequestMonitor and tcp/client.WithRequestMonitor for the full
// list.
//
// If it returns an error, the connection is closed, also for a request with an
// unrecognized critical option, which was answered with 4.02 before. If it
// returns true, the message is dropped and no response is sent for it, not
// even the 4.02 Bad Option that RFC 7252, section 5.4.1 requires for a Confirmable request
// with an unrecognized critical option.
//
// The request is borrowed: the monitor must not modify it, and must not keep
// it, or anything that refers to its data, after it returns.
func WithRequestMonitor[F WithRequestMonitorFunc](requestMonitor F) WithRequestMonitorOpt[F] {
	return WithRequestMonitorOpt[F]{
		f: requestMonitor,
	}
}

// CloseSocketOpt close socket option.
type CloseSocketOpt struct{}

func (o CloseSocketOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.CloseSocket = true
}

func (o CloseSocketOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.CloseSocket = true
}

// WithCloseSocket closes socket at the close connection.
func WithCloseSocket() CloseSocketOpt {
	return CloseSocketOpt{}
}

// DialerOpt dialer option.
type DialerOpt struct {
	dialer *net.Dialer
}

func (o DialerOpt) UDPClientApply(cfg *udpClient.Config) {
	if o.dialer != nil {
		cfg.Dialer = o.dialer
	}
}

func (o DialerOpt) TCPClientApply(cfg *tcpClient.Config) {
	if o.dialer != nil {
		cfg.Dialer = o.dialer
	}
}

// WithDialer set dialer for dial.
func WithDialer(dialer *net.Dialer) DialerOpt {
	return DialerOpt{
		dialer: dialer,
	}
}

// ConnectionCacheOpt network option.
type MessagePoolOpt struct {
	messagePool *pool.Pool
}

func (o MessagePoolOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.MessagePool = o.messagePool
}

func (o MessagePoolOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.MessagePool = o.messagePool
}

func (o MessagePoolOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.MessagePool = o.messagePool
}

func (o MessagePoolOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.MessagePool = o.messagePool
}

func (o MessagePoolOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.MessagePool = o.messagePool
}

// WithMessagePool configure's message pool for acquire/releasing coap messages.
// The pool keeps up to its maxNumMessages released messages until they are
// acquired again; see pool.New.
func WithMessagePool(messagePool *pool.Pool) MessagePoolOpt {
	return MessagePoolOpt{
		messagePool: messagePool,
	}
}

// GetTokenOpt token option.
type GetTokenOpt struct {
	getToken client.GetTokenFunc
}

func (o GetTokenOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.GetToken = o.getToken
}

func (o GetTokenOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.GetToken = o.getToken
}

func (o GetTokenOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.GetToken = o.getToken
}

func (o GetTokenOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.GetToken = o.getToken
}

func (o GetTokenOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.GetToken = o.getToken
}

// WithGetToken set function for generating tokens.
func WithGetToken(getToken client.GetTokenFunc) GetTokenOpt {
	return GetTokenOpt{getToken: getToken}
}

// LimitClientParallelRequestOpt limit's number of parallel requests from client.
type LimitClientParallelRequestOpt struct {
	limitClientParallelRequests int64
}

func (o LimitClientParallelRequestOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.LimitClientParallelRequests = o.limitClientParallelRequests
}

func (o LimitClientParallelRequestOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.LimitClientParallelRequests = o.limitClientParallelRequests
}

func (o LimitClientParallelRequestOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.LimitClientParallelRequests = o.limitClientParallelRequests
}

func (o LimitClientParallelRequestOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.LimitClientParallelRequests = o.limitClientParallelRequests
}

func (o LimitClientParallelRequestOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.LimitClientParallelRequests = o.limitClientParallelRequests
}

// WithLimitClientParallelRequestOpt limits number of parallel requests from client. (default: 1)
func WithLimitClientParallelRequest(limitClientParallelRequests int64) LimitClientParallelRequestOpt {
	return LimitClientParallelRequestOpt{limitClientParallelRequests: limitClientParallelRequests}
}

// LimitClientEndpointParallelRequestOpt limit's number of parallel requests to endpoint by client.
type LimitClientEndpointParallelRequestOpt struct {
	limitClientEndpointParallelRequests int64
}

func (o LimitClientEndpointParallelRequestOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.LimitClientEndpointParallelRequests = o.limitClientEndpointParallelRequests
}

func (o LimitClientEndpointParallelRequestOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.LimitClientEndpointParallelRequests = o.limitClientEndpointParallelRequests
}

func (o LimitClientEndpointParallelRequestOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.LimitClientEndpointParallelRequests = o.limitClientEndpointParallelRequests
}

func (o LimitClientEndpointParallelRequestOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.LimitClientEndpointParallelRequests = o.limitClientEndpointParallelRequests
}

func (o LimitClientEndpointParallelRequestOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.LimitClientEndpointParallelRequests = o.limitClientEndpointParallelRequests
}

// WithLimitClientEndpointParallelRequest limits parallel requests to the same CoAP target
// (Uri-Host, Uri-Port, Uri-Path, Proxy-Uri, and Proxy-Scheme; Uri-Query is excluded).
// The default limit is 1.
func WithLimitClientEndpointParallelRequest(limitClientEndpointParallelRequests int64) LimitClientEndpointParallelRequestOpt {
	return LimitClientEndpointParallelRequestOpt{limitClientEndpointParallelRequests: limitClientEndpointParallelRequests}
}

// ReceivedMessageQueueSizeOpt limit's message queue size for received messages.
type ReceivedMessageQueueSizeOpt struct {
	receivedMessageQueueSize int
}

func (o ReceivedMessageQueueSizeOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.ReceivedMessageQueueSize = o.receivedMessageQueueSize
}

func (o ReceivedMessageQueueSizeOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.ReceivedMessageQueueSize = o.receivedMessageQueueSize
}

func (o ReceivedMessageQueueSizeOpt) UDPServerApply(cfg *udpServer.Config) {
	cfg.ReceivedMessageQueueSize = o.receivedMessageQueueSize
}

func (o ReceivedMessageQueueSizeOpt) DTLSServerApply(cfg *dtlsServer.Config) {
	cfg.ReceivedMessageQueueSize = o.receivedMessageQueueSize
}

func (o ReceivedMessageQueueSizeOpt) UDPClientApply(cfg *udpClient.Config) {
	cfg.ReceivedMessageQueueSize = o.receivedMessageQueueSize
}

// WithReceivedMessageQueueSize limit's message queue size for received messages. (default: 16)
//
// A UDP or DTLS connection keeps room for at least one message. A UDP or DTLS
// server drops a message for a peer whose queue is full instead of waiting, so
// that it keeps reading (the UDP server its other peers, the DTLS server the
// connection, DTLS alerts included) and reports the drops to the errors
// callback; with Q-Block enabled, it keeps room for twice MAX_PAYLOADS
// messages (RFC 9177 section 7.2), so a burst of payloads fits.
//
// The size also bounds how many requests of a connection that wait for a slot
// of the parallel request limits (or, over UDP, for NSTART) may have handed the
// reading of received messages over to another goroutine at once. A request
// sent from a handler beyond that bound waits on the reader, so received
// messages, responses included, wait until one of those waits ends: if their
// slots are never freed, until the context of one of them ends or the
// connection closes. Send requests from handlers with a context that has
// a deadline, not with the connection's context alone.
func WithReceivedMessageQueueSize(receivedMessageQueueSize int) ReceivedMessageQueueSizeOpt {
	return ReceivedMessageQueueSizeOpt{receivedMessageQueueSize: receivedMessageQueueSize}
}
