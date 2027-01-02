package client

import (
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
)

var DefaultConfig = func() Config {
	opts := Config{
		Common: config.NewCommon[*Conn](),
		CreateInactivityMonitor: func() InactivityMonitor {
			return inactivity.NewNilMonitor[*Conn]()
		},
		RequestMonitor: func(*Conn, *pool.Message) (bool, error) {
			return false, nil
		},
		Dialer:              &net.Dialer{Timeout: time.Second * 3},
		Net:                 "tcp",
		ConnectionCacheSize: 2048,
		HandshakeTimeout:    handshake.DefaultTimeout,
	}
	opts.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		switch r.Code() {
		case codes.GET, codes.POST, codes.PUT, codes.DELETE, codes.FETCH, codes.PATCH, codes.IPATCH:
			if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
				opts.Errors(fmt.Errorf("client handler: cannot set response: %w", err))
			}
		}
	}
	return opts
}()

type Config struct {
	config.Common[*Conn]
	CreateInactivityMonitor         CreateInactivityMonitorFunc
	RequestMonitor                  RequestMonitorFunc
	Net                             string
	Dialer                          *net.Dialer
	TLSCfg                          *tls.Config
	Handler                         HandlerFunc
	ConnectionCacheSize             uint16
	DisablePeerTCPSignalMessageCSMs bool
	CloseSocket                     bool
	DisableTCPSignalMessageCSM      bool
	// RequirePeerCSM aborts the connection when the first message of the peer
	// is not a CSM (RFC 8323 section 5.3). The server sets it, unless
	// DisablePeerTCPSignalMessageCSMs is set.
	RequirePeerCSM        bool
	CSMExchangeTimeout    time.Duration
	OSCOREExchangeTimeout time.Duration
	// MaxUnsplitBodySize limits the body of a message that is sent whole
	// because it cannot be sent in blocks; nonpositive values, the default,
	// disable the limit. See options.WithMaxUnsplitBodySize.
	MaxUnsplitBodySize int64
	// WriteTimeout bounds network writes. Nonpositive values disable the timeout.
	// On TCP and TLS it bounds waiting for other writes and for the TLS
	// handshake, and then the write of the message from its start, so one
	// message may take up to twice WriteTimeout in all.
	WriteTimeout time.Duration
	// HandshakeTimeout bounds the lazy TLS handshake of a client connection;
	// nonpositive values disable it.
	HandshakeTimeout time.Duration
}
