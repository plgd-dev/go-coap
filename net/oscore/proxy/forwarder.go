// Package proxy provides a minimal opaque forwarder for OSCORE-protected
// CoAP requests. It routes on the outer Proxy-Uri authority and does not
// inspect or modify the encrypted request payload or OSCORE option.
package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

var (
	ErrInvalidRequest         = errors.New("invalid OSCORE proxy request")
	ErrBadGateway             = errors.New("invalid OSCORE proxy origin response")
	ErrTargetNotAllowed       = errors.New("OSCORE proxy target is not allowed")
	ErrRateLimited            = errors.New("OSCORE proxy request rate limited")
	ErrUnsupportedOperation   = errors.New("unsupported OSCORE proxy operation")
	ErrInvalidForwarderConfig = errors.New("invalid OSCORE proxy forwarder configuration")
	ErrHopLimitReached        = errors.New("OSCORE proxy hop limit reached")
	ErrHopLimitLoop           = errors.New("OSCORE proxy loop detected in diagnostic payload")
)

// defaultInitialHopLimit is the default Hop-Limit RFC 8768 section 3 requires
// when no value is explicitly configured.
const defaultInitialHopLimit = 16

// RoundTripper sends a CoAP request to the selected target and returns its
// response. Implementations should use a fresh transport connection per
// request unless they provide collision-safe token rewriting. The Message ID of
// the request is unset (-1): a client connection assigns one when it sends the
// request, other implementations must set one themselves before they encode it
// for UDP.
type RoundTripper interface {
	RoundTrip(context.Context, oscore.ProxyTarget, message.Message) (message.Message, error)
}

// RoundTripperFunc adapts a function to the RoundTripper interface.
type RoundTripperFunc func(context.Context, oscore.ProxyTarget, message.Message) (message.Message, error)

// RoundTrip sends the request using the function.
func (f RoundTripperFunc) RoundTrip(ctx context.Context, target oscore.ProxyTarget, request message.Message) (message.Message, error) {
	return f(ctx, target, request)
}

// TargetPolicy authorizes a destination before the forwarder contacts it.
// Applications should implement an allowlist; a nil policy is not permitted.
// A policy that permits hostnames must ensure they are resolved and the
// resulting IP is pinned by the RoundTripper. Resolving a hostname once for
// policy evaluation but again during dialing permits DNS rebinding and SSRF.
type TargetPolicy func(context.Context, oscore.ProxyTarget) bool

// AllowPublicIPLiteralTarget accepts only literal public IP destinations.
// It rejects hostnames as well as loopback, private, link-local, multicast,
// and unspecified addresses, special-use ranges, and any IPv6 address that
// is not in the global unicast block 2000::/3. Only ports 5683 and 5684 are
// permitted.
// Applications with DNS targets should instead resolve and pin addresses in
// their policy and RoundTripper.
func AllowPublicIPLiteralTarget(ctx context.Context, target oscore.ProxyTarget) bool {
	return AllowPublicIPLiteralTargetWithPorts(ctx, target, 5683, 5684)
}

// AllowPublicIPLiteralTargetWithPorts is AllowPublicIPLiteralTarget with an
// application-configured allowlist of destination ports.
func AllowPublicIPLiteralTargetWithPorts(
	_ context.Context, target oscore.ProxyTarget, allowedPorts ...uint16,
) bool {
	if !targetPortAllowed(target.Port, allowedPorts) {
		return false
	}
	ip, err := netip.ParseAddr(target.Host)
	if err != nil || ip.Zone() != "" {
		return false
	}
	if isDeniedTargetPrefix(ip) {
		return false
	}
	ip = ip.Unmap()
	return isPublicTargetIP(ip)
}

func targetPortAllowed(targetPort string, allowedPorts []uint16) bool {
	port, err := strconv.ParseUint(targetPort, 10, 16)
	if err != nil {
		return false
	}
	for _, allowedPort := range allowedPorts {
		if allowedPort != 0 && port == uint64(allowedPort) {
			return true
		}
	}
	return false
}

func isPublicTargetIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if ip.Is6() && !globalUnicastIPv6Prefix.Contains(ip) {
		return false
	}
	return !isDeniedTargetPrefix(ip)
}

// globalUnicastIPv6Prefix is the only block with public IPv6 unicast addresses.
// netip.Addr.IsGlobalUnicast is also true for the reserved space outside it.
var globalUnicastIPv6Prefix = ipv6Prefix(0x20, 0x00, 3) // 2000::/3

// ipv6Prefix returns the prefix of an IPv6 address that starts with the bytes
// first and second, followed by zeros.
func ipv6Prefix(first, second byte, bits int) netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom16([16]byte{first, second}), bits)
}

func isDeniedTargetPrefix(ip netip.Addr) bool {
	for _, prefix := range deniedPublicTargetPrefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

var deniedPublicTargetPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("fec0::/10"),
	ipv6Prefix(0x20, 0x01, 23), // 2001::/23, IETF protocol assignments
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	ipv6Prefix(0x3f, 0xfe, 16), // 3ffe::/16, the former 6bone
	netip.MustParsePrefix("3fff::/20"),
}

// Forwarder implements a one-request/one-response OSCORE forwarding path.
// The surrounding CoAP transport handles Outer Blockwise when enabled.
// RoundTripper implementations should use Blockwise for large envelopes.
// The forwarder does not provide caching, Observe, or proxy session management.
// OnError is called for forwarding errors. When it is nil, errors are not
// logged by the package.
type Forwarder struct {
	RoundTripper RoundTripper
	AllowTarget  TargetPolicy
	// RateLimit rejects a request when it returns false. It is optional; when
	// configured, it runs after target authorization and before forwarding.
	// The peer is nil for direct Forward calls that do not provide transport
	// metadata.
	RateLimit func(context.Context, net.Addr, oscore.ProxyTarget) bool
	OnError   func(error)
	// InitialHopLimit is the Hop-Limit inserted into a forwarded request that
	// carries none, so that loops through proxies which omit the option are
	// still bounded (RFC 8768 section 3). Zero selects 16.
	InitialHopLimit uint8
	// ProxyID is included in diagnostic payloads for 5.08 responses and used
	// to detect loops in received 5.08 responses. If empty, ForwardFrom uses
	// the hostname; ServeCOAP derives it from the local address, or hostname
	// and port for wildcard listeners. Configure an explicit ID when a stable,
	// deployment-unique value is needed.
	ProxyID string
	// MaxDiagnosticPayloadSize is the diagnostic payload budget, in bytes,
	// remaining after accounting for the path MTU and other message fields
	// when relaying received 5.08 responses. Oversized received payloads are
	// passed through unchanged. Zero disables adding an intermediate proxy
	// identifier because no path-MTU budget is known.
	MaxDiagnosticPayloadSize int
	// StripDiagnosticPayload removes diagnostic payloads from received 5.08
	// responses before forwarding them. Locally generated 5.08 responses keep
	// the detecting proxy's identifier as required by RFC 8768 section 4. Use
	// this privacy option only at an administrative-domain boundary (section 7).
	StripDiagnosticPayload bool
}

// Forward validates and routes an opaque OSCORE request. The Proxy-Uri must
// contain only its authority, as produced by Context.ProtectRequest.
func (f *Forwarder) Forward(ctx context.Context, request message.Message) (message.Message, error) {
	return f.ForwardFrom(ctx, nil, request)
}

// ForwardFrom validates and routes an opaque OSCORE request while exposing the
// transport peer to the optional rate limiter.
func (f *Forwarder) ForwardFrom(ctx context.Context, peer net.Addr, request message.Message) (message.Message, error) {
	proxyID := f.proxyIdentifier()
	if proxyID == "" {
		proxyID = hostnameProxyIdentifier()
	}
	return f.forwardFrom(ctx, peer, request, proxyID)
}

func (f *Forwarder) forwardFrom(
	ctx context.Context,
	peer net.Addr,
	request message.Message,
	proxyID string,
) (message.Message, error) {
	target, err := f.validate(ctx, request)
	if err != nil {
		return message.Message{}, err
	}
	forwarded, err := prepareForwardedRequest(request, target, f.InitialHopLimit)
	if err != nil {
		return message.Message{}, err
	}
	if f.RateLimit != nil && !f.RateLimit(ctx, peer, target) {
		return message.Message{}, fmt.Errorf("%w: %q", ErrRateLimited, target.AuthorityURI())
	}
	response, err := f.RoundTripper.RoundTrip(ctx, target, forwarded)
	if err != nil {
		return message.Message{}, fmt.Errorf("forward OSCORE request to %q: %w", target.AuthorityURI(), err)
	}
	if !oscore.IsResponseCode(response.Code) || !bytes.Equal(response.Token, request.Token) {
		return message.Message{}, fmt.Errorf("%w: origin returned an invalid response code or token", ErrBadGateway)
	}
	if response.Code == codes.HopLimitReached {
		if proxyID == "" {
			return message.Message{}, fmt.Errorf("%w: configure ProxyID when no local identifier can be derived",
				ErrInvalidForwarderConfig)
		}
		response, err = f.prepareHopLimitResponse(response, proxyID)
		if err != nil {
			return message.Message{}, err
		}
	}
	return response, nil
}

func (f *Forwarder) validate(ctx context.Context, request message.Message) (oscore.ProxyTarget, error) {
	if f == nil || f.RoundTripper == nil || f.AllowTarget == nil {
		return oscore.ProxyTarget{}, ErrInvalidForwarderConfig
	}
	if err := f.validateDiagnosticConfig(); err != nil {
		return oscore.ProxyTarget{}, err
	}
	if request.Code != codes.POST {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: outer request code must be POST", ErrUnsupportedOperation)
	}
	proxyURI, foundProxyURI := singleOption(request.Options, message.ProxyURI)
	if !foundProxyURI {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: missing Proxy-Uri", ErrInvalidRequest)
	}
	oscoreOption, foundOSCORE := singleOption(request.Options, message.OSCORE)
	if !foundOSCORE {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: missing OSCORE option", ErrInvalidRequest)
	}
	if _, err := oscore.UnmarshalOption(oscoreOption.Value); err != nil {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: malformed OSCORE option: %w", ErrInvalidRequest, err)
	}
	for _, option := range request.Options {
		if oscore.ClassifyOption(option.ID) == oscore.ClassE {
			return oscore.ProxyTarget{}, fmt.Errorf("%w: exposed Class E option %d", ErrInvalidRequest, option.ID)
		}
	}
	target, err := parseAuthorityProxyURI(string(proxyURI.Value))
	if err != nil {
		return oscore.ProxyTarget{}, err
	}
	if !f.AllowTarget(ctx, target) {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: %q", ErrTargetNotAllowed, target.AuthorityURI())
	}
	return target, nil
}

// parseAuthorityProxyURI parses the outer Proxy-Uri, which must contain only
// an authority. The path is checked before its dot segments are resolved:
// "coap://host/a/.." resolves to no path, but an OSCORE client that sends
// only the authority never builds it.
func parseAuthorityProxyURI(value string) (oscore.ProxyTarget, error) {
	target, err := oscore.ParseProxyURI(value)
	if err != nil {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: invalid Proxy-Uri: %w", ErrInvalidRequest, err)
	}
	uri, err := url.Parse(value)
	if err != nil || (uri.Path != "" && uri.Path != "/") || len(target.Path) != 0 || len(target.Query) != 0 {
		return oscore.ProxyTarget{}, fmt.Errorf("%w: Proxy-Uri must contain only an authority", ErrInvalidRequest)
	}
	return target, nil
}

func (f *Forwarder) validateDiagnosticConfig() error {
	if !validProxyIdentifier(f.ProxyID) ||
		f.MaxDiagnosticPayloadSize < 0 {
		return ErrInvalidForwarderConfig
	}
	return nil
}

func validProxyIdentifier(proxyID string) bool {
	return utf8.ValidString(proxyID) && !strings.ContainsRune(proxyID, ' ')
}

func prepareForwardedRequest(
	request message.Message, target oscore.ProxyTarget, initialHopLimit uint8,
) (message.Message, error) {
	hopLimit, err := nextHopLimit(request.Options, initialHopLimit)
	if err != nil {
		return message.Message{}, err
	}
	forwarded := message.Message{
		Token: append(message.Token(nil), request.Token...),
		Code:  request.Code,
		Type:  request.Type,
		// The ID belongs to the hop from the client. The connection to the
		// target assigns its own, so that requests of two clients never share one.
		MessageID: -1,
		Options:   make(message.Options, 0, len(request.Options)+2),
		Payload:   append([]byte(nil), request.Payload...),
	}
	forwarded.Options = append(forwarded.Options, message.Option{
		ID: message.HopLimit, Value: []byte{hopLimit},
	})
	hopLimitSeen := false
	for _, option := range request.Options {
		switch option.ID {
		case message.ProxyURI, message.ProxyScheme, message.URIHost, message.URIPort:
			continue
		case message.HopLimit:
			if !hopLimitSeen {
				hopLimitSeen = true
				continue
			}
			// Hop-Limit is elective, so ignore supernumerary occurrences
			// as unknown elective options (RFC 7252 section 5.4.5).
			continue
		}
		forwarded.Options = append(forwarded.Options, message.Option{
			ID: option.ID, Value: append([]byte(nil), option.Value...),
		})
	}
	forwarded.Options = append(forwarded.Options, message.Option{
		ID: message.URIHost, Value: []byte(target.Host),
	})
	if target.Port != defaultPort(target.Scheme) {
		var encodedPort [4]byte
		port, parseErr := strconv.ParseUint(target.Port, 10, 32)
		if parseErr != nil {
			return message.Message{}, fmt.Errorf("%w: parse destination port: %w", ErrInvalidRequest, parseErr)
		}
		n, encodeErr := message.EncodeUint32(encodedPort[:], uint32(port))
		if encodeErr != nil {
			return message.Message{}, fmt.Errorf("%w: encode destination port: %w", ErrInvalidRequest, encodeErr)
		}
		forwarded.Options = append(forwarded.Options, message.Option{
			ID: message.URIPort, Value: append([]byte(nil), encodedPort[:n]...),
		})
	}
	sortOptions(forwarded.Options)
	return forwarded, nil
}

// nextHopLimit returns the Hop-Limit to forward: the received value decremented
// by one, or a fresh initial value when the request carries none. A request that
// cannot be forwarded another hop yields ErrHopLimitReached.
func nextHopLimit(options message.Options, initial uint8) (uint8, error) {
	for _, option := range options {
		if option.ID != message.HopLimit {
			continue
		}
		// RFC 8768 defines Hop-Limit as a one-byte unsigned integer.
		if len(option.Value) != 1 || option.Value[0] == 0 {
			return 0, fmt.Errorf("%w: Hop-Limit must be one byte between 1 and 255", ErrInvalidRequest)
		}
		if option.Value[0] == 1 {
			return 0, ErrHopLimitReached
		}
		return option.Value[0] - 1, nil
	}
	if initial == 0 {
		initial = defaultInitialHopLimit
	}
	if initial == 1 {
		return 0, ErrHopLimitReached
	}
	return initial - 1, nil
}

// ServeCOAP adapts the forwarder to a mux.Handler. An error response has no
// payload, so that it is not larger than a request whose source address may be
// forged (RFC 7252 section 11.3); only 5.08 names the proxy.
func (f *Forwarder) ServeCOAP(w mux.ResponseWriter, r *mux.Message) {
	proxyID := f.proxyIdentifier()
	if proxyID == "" {
		proxyID = localProxyIdentifier(w.Conn())
	}
	if !validProxyIdentifier(proxyID) || proxyID == "" {
		err := fmt.Errorf("%w: configure ProxyID when no valid local identifier can be derived",
			ErrInvalidForwarderConfig)
		f.report(err)
		if responseErr := w.SetResponse(errorCode(err), 0, nil); responseErr != nil {
			f.report(fmt.Errorf("write OSCORE proxy error response: %w", responseErr))
		}
		return
	}
	body, err := r.ReadBody()
	if err == nil {
		var response message.Message
		response, err = f.forwardFrom(r.Context(), w.Conn().RemoteAddr(), message.Message{
			Token:     r.Token(),
			Code:      r.Code(),
			Type:      r.Type(),
			MessageID: r.MessageID(),
			Options:   oscore.CloneOptions(r.Options()),
			Payload:   body,
		}, proxyID)
		if err == nil {
			out := w.Message()
			out.SetCode(response.Code)
			out.ResetOptionsTo(response.Options)
			out.SetBody(bytes.NewReader(response.Payload))
			return
		}
	}
	f.report(err)
	code := errorCode(err)
	if code == codes.HopLimitReached {
		if responseErr := w.SetResponse(code, 0, nil); responseErr != nil {
			f.report(fmt.Errorf("write OSCORE proxy error response: %w", responseErr))
			return
		}
		setHopLimitErrorResponse(w.Message(), proxyID)
		return
	}
	if responseErr := w.SetResponse(code, 0, nil); responseErr != nil {
		f.report(fmt.Errorf("write OSCORE proxy error response: %w", responseErr))
	}
}

func (f *Forwarder) proxyIdentifier() string {
	if f == nil {
		return ""
	}
	return f.ProxyID
}

func localProxyIdentifier(conn mux.Conn) string {
	if conn == nil {
		return hostnameProxyIdentifier()
	}
	netConn := conn.NetConn()
	if netConn == nil {
		return hostnameProxyIdentifier()
	}
	localAddr := netConn.LocalAddr()
	if localAddr == nil {
		return hostnameProxyIdentifier()
	}
	host, port, err := net.SplitHostPort(localAddr.String())
	if err == nil {
		if ip, parseErr := netip.ParseAddr(strings.Trim(host, "[]")); parseErr == nil && ip.IsUnspecified() {
			hostname := hostnameProxyIdentifier()
			if hostname == "" {
				return ""
			}
			return net.JoinHostPort(hostname, port)
		}
	}
	return localAddr.String()
}

func hostnameProxyIdentifier() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" || !validProxyIdentifier(hostname) {
		return ""
	}
	return hostname
}

func (f *Forwarder) prepareHopLimitResponse(
	response message.Message,
	proxyID string,
) (message.Message, error) {
	response.Options = response.Options.Remove(message.ContentFormat)
	if proxyID != "" && diagnosticContainsProxyID(response.Payload, proxyID) {
		return message.Message{}, fmt.Errorf("%w: %q", ErrHopLimitLoop, proxyID)
	}
	if f.StripDiagnosticPayload {
		response.Payload = nil
		return response, nil
	}
	if proxyID == "" || f.MaxDiagnosticPayloadSize == 0 {
		return response, nil
	}
	payload := append([]byte(nil), proxyID...)
	if len(response.Payload) != 0 {
		payload = append(payload, ' ')
		payload = append(payload, response.Payload...)
	}
	if f.MaxDiagnosticPayloadSize > 0 && len(payload) > f.MaxDiagnosticPayloadSize {
		return response, nil
	}
	response.Payload = payload
	return response, nil
}

func diagnosticContainsProxyID(payload []byte, proxyID string) bool {
	// Without collecting the fields, as the payload may hold many.
	for field := range bytes.SplitSeq(payload, []byte{' '}) {
		if string(field) == proxyID {
			return true
		}
	}
	return false
}

func hopLimitDiagnosticPayload(proxyID string) []byte {
	return []byte(proxyID)
}

func setHopLimitErrorResponse(response *pool.Message, proxyID string) {
	response.SetCode(codes.HopLimitReached)
	response.ResetOptionsTo(nil)
	response.SetBody(bytes.NewReader(hopLimitDiagnosticPayload(proxyID)))
}

func (f *Forwarder) report(err error) {
	if f != nil && f.OnError != nil {
		f.OnError(err)
	}
}

func errorCode(err error) codes.Code {
	switch {
	case errors.Is(err, ErrBadGateway):
		return codes.BadGateway
	case errors.Is(err, ErrInvalidRequest):
		return codes.BadRequest
	case errors.Is(err, ErrTargetNotAllowed):
		return codes.Forbidden
	case errors.Is(err, ErrRateLimited):
		return codes.TooManyRequests
	case errors.Is(err, ErrUnsupportedOperation):
		return codes.ProxyingNotSupported
	case errors.Is(err, ErrHopLimitReached):
		return codes.HopLimitReached
	case errors.Is(err, ErrHopLimitLoop):
		return codes.HopLimitReached
	default:
		return codes.BadGateway
	}
}

func singleOption(options message.Options, id message.OptionID) (message.Option, bool) {
	var found message.Option
	count := 0
	for _, option := range options {
		if option.ID == id {
			found = option
			count++
		}
	}
	return found, count == 1
}

func sortOptions(options message.Options) {
	for i := 1; i < len(options); i++ {
		for j := i; j > 0 && options[j].ID < options[j-1].ID; j-- {
			options[j], options[j-1] = options[j-1], options[j]
		}
	}
}

func defaultPort(scheme string) string {
	if scheme == "coaps" {
		return "5684"
	}
	return "5683"
}

var _ mux.Handler = (*Forwarder)(nil)
