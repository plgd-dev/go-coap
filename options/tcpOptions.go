package options

import (
	"crypto/tls"
	"time"

	tcpClient "github.com/plgd-dev/go-coap/v3/tcp/client"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
)

// DisablePeerTCPSignalMessageCSMsOpt coap-tcp csm option.
type DisablePeerTCPSignalMessageCSMsOpt struct{}

func (o DisablePeerTCPSignalMessageCSMsOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.DisablePeerTCPSignalMessageCSMs = true
}

func (o DisablePeerTCPSignalMessageCSMsOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.DisablePeerTCPSignalMessageCSMs = true
}

// WithDisablePeerTCPSignalMessageCSMs ignores the CSM of the peer. A server with
// this option also serves clients that do not send a CSM as their first message,
// such as those with WithDisableTCPSignalMessageCSM; without it, it aborts their
// connections (RFC 8323 section 5.3).
func WithDisablePeerTCPSignalMessageCSMs() DisablePeerTCPSignalMessageCSMsOpt {
	return DisablePeerTCPSignalMessageCSMsOpt{}
}

// DisableTCPSignalMessageCSMOpt coap-tcp csm option.
type DisableTCPSignalMessageCSMOpt struct{}

func (o DisableTCPSignalMessageCSMOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.DisableTCPSignalMessageCSM = true
}

func (o DisableTCPSignalMessageCSMOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.DisableTCPSignalMessageCSM = true
}

// WithDisableTCPSignalMessageCSM sends no CSM to the peer. A server refuses such
// a client unless it has WithDisablePeerTCPSignalMessageCSMs.
func WithDisableTCPSignalMessageCSM() DisableTCPSignalMessageCSMOpt {
	return DisableTCPSignalMessageCSMOpt{}
}

type CSMExchangeTimeoutOpt struct {
	timeout time.Duration
}

func (o CSMExchangeTimeoutOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.CSMExchangeTimeout = o.timeout
}

func WithCSMExchangeTimeout(timeout time.Duration) CSMExchangeTimeoutOpt {
	return CSMExchangeTimeoutOpt{
		timeout: timeout,
	}
}

// MaxUnsplitBodySizeOpt limits the bodies that are sent whole.
type MaxUnsplitBodySizeOpt struct {
	size int64
}

func (o MaxUnsplitBodySizeOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.MaxUnsplitBodySize = o.size
}

func (o MaxUnsplitBodySizeOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.MaxUnsplitBodySize = o.size
}

// WithMaxUnsplitBodySize limits, in bytes, the body of a message that is sent
// over TCP or TLS in one piece because it cannot be sent in blocks: the CSM of
// the peer did not announce Block-Wise-Transfer (RFC 8323 section 5.3.2), or
// block-wise transfer is disabled, or a function set with
// WithProcessReceivedMessageFunc answers without the handler it was given, which
// splits responses. Such a message is held in memory as a whole
// until it is written.
//
// A response of a handler over the limit is replaced with 5.00 (Internal Server
// Error) and reported to the function set with WithErrors. A request, or a
// response written with WriteMessage, returns an error that wraps
// client.RequestNotSentError and blockwise.ErrRequestEntityTooLarge.
//
// Zero or a negative size disables the limit, which is the default: go-coap
// itself does not announce Block-Wise-Transfer, so a limit also applies between
// two go-coap peers. A CSM that has not arrived yet counts as one that announces
// nothing; see WithCSMExchangeTimeout for clients.
func WithMaxUnsplitBodySize(size int64) MaxUnsplitBodySizeOpt {
	return MaxUnsplitBodySizeOpt{size: size}
}

// TLSOpt tls configuration option.
type TLSOpt struct {
	tlsCfg *tls.Config
}

func (o TLSOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.TLSCfg = o.tlsCfg
}

// WithTLS creates tls connection.
func WithTLS(cfg *tls.Config) TLSOpt {
	return TLSOpt{
		tlsCfg: cfg,
	}
}

// ConnectionCacheOpt network option.
type ConnectionCacheSizeOpt struct {
	connectionCacheSize uint16
}

func (o ConnectionCacheSizeOpt) TCPServerApply(cfg *tcpServer.Config) {
	cfg.ConnectionCacheSize = o.connectionCacheSize
}

func (o ConnectionCacheSizeOpt) TCPClientApply(cfg *tcpClient.Config) {
	cfg.ConnectionCacheSize = o.connectionCacheSize
}

// WithConnectionCacheSize configures the size of the read buffer a connection
// keeps between messages. A larger message grows the buffer until it is
// received; while the start of another message waits in it, up to four times
// the size is kept.
func WithConnectionCacheSize(connectionCacheSize uint16) ConnectionCacheSizeOpt {
	return ConnectionCacheSizeOpt{
		connectionCacheSize: connectionCacheSize,
	}
}
