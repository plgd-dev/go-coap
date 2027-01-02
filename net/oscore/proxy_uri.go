package oscore

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/plgd-dev/go-coap/v3/message"
)

// ProxyTarget is a CoAP origin extracted from a Proxy-Uri. Path and Query
// contain decoded URI components and are populated when present.
type ProxyTarget struct {
	Scheme string
	Host   string
	Port   string
	Path   []string
	Query  []string
}

// maxProxyURIComponents is the maximum number of path segments and of query
// components of a Proxy-Uri, as each of them becomes an option.
const maxProxyURIComponents = 8 * message.MaxDecodedOptions

// ParseProxyURI parses a coap or coaps Proxy-Uri and decomposes its path and
// query into the components used by OSCORE and CoAP proxy processing. More than
// 8192 path segments or query components return message.ErrTooManyOptions.
func ParseProxyURI(value string) (ProxyTarget, error) {
	uri, err := url.Parse(value)
	if err != nil {
		return ProxyTarget{}, fmt.Errorf("%w: invalid Proxy-Uri: %w", ErrInvalidOSCOREMessage, err)
	}
	if strings.Contains(value, "#") {
		return ProxyTarget{}, fmt.Errorf("%w: Proxy-Uri must not include a fragment", ErrInvalidOSCOREMessage)
	}
	target, err := parseProxyAuthority(uri)
	if err != nil {
		return ProxyTarget{}, err
	}
	target.Path, target.Query, err = parseProxyPath(uri)
	if err != nil {
		return ProxyTarget{}, err
	}
	return target, nil
}

func parseProxyAuthority(uri *url.URL) (ProxyTarget, error) {
	scheme := strings.ToLower(uri.Scheme)
	if (scheme != "coap" && scheme != "coaps") || uri.Opaque != "" || uri.Host == "" ||
		uri.User != nil || uri.Fragment != "" {
		return ProxyTarget{}, fmt.Errorf("%w: Proxy-Uri must be an absolute coap or coaps URI without userinfo or fragment", ErrInvalidOSCOREMessage)
	}
	host := strings.ToLower(uri.Hostname())
	if host == "" {
		return ProxyTarget{}, fmt.Errorf("%w: Proxy-Uri has an empty host", ErrInvalidOSCOREMessage)
	}
	if !validProxyHost(uri.Host, host) {
		return ProxyTarget{}, fmt.Errorf("%w: invalid Proxy-Uri host", ErrInvalidOSCOREMessage)
	}
	port := uri.Port()
	if port == "" && strings.HasSuffix(uri.Host, ":") {
		return ProxyTarget{}, fmt.Errorf("%w: invalid Proxy-Uri port", ErrInvalidOSCOREMessage)
	}
	if port == "" {
		port = defaultProxyPort(scheme)
	} else {
		portNumber, parseErr := strconv.Atoi(port)
		if parseErr != nil || portNumber < 1 || portNumber > 65535 {
			return ProxyTarget{}, fmt.Errorf("%w: invalid Proxy-Uri port", ErrInvalidOSCOREMessage)
		}
		port = strconv.Itoa(portNumber)
	}
	return ProxyTarget{Scheme: scheme, Host: host, Port: port}, nil
}

// maxProxyHostLength is the maximum length of a Uri-Host option value (RFC
// 7252, Section 5.10.1), which the host of a Proxy-Uri becomes when a proxy
// forwards the request to the origin.
const maxProxyHostLength = 255

// validProxyHost reports whether host, the host of authority, is one an origin
// can have: an IP-literal that holds an address without a zone identifier,
// which names an interface of the sending node and must not be sent to another
// one (RFC 6874, Section 1), or a reg-name (RFC 3986, Section 3.2.2). url.Parse
// is lenient about both: it keeps "[", "]", "<", ">" and the quotation mark in
// a reg-name and does not parse the address of an IP-literal, so "coap://]"
// parses with the host "]", "coap://[zone]" with the host "zone" and
// "coap://::1" with the host ":" and the port 1.
func validProxyHost(authority, host string) bool {
	if len(host) > maxProxyHostLength {
		return false
	}
	if strings.HasPrefix(authority, "[") {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Zone() == ""
	}
	return !strings.ContainsAny(host, ":[]<>\"")
}

func parseProxyPath(uri *url.URL) ([]string, []string, error) {
	// The received path is split before its segments are decoded (RFC 7252,
	// Section 6.4). EscapedPath encodes the decoded path again when the path
	// has a character that a URI does not allow, and a %2F is then a separator.
	// RawPath is empty when EscapedPath returns the path as received.
	escapedPath := uri.RawPath
	if escapedPath == "" {
		escapedPath = uri.EscapedPath()
	}
	if strings.Count(escapedPath, "/") > maxProxyURIComponents {
		return nil, nil, fmt.Errorf("%w: Proxy-Uri path: %w", ErrInvalidOSCOREMessage, message.ErrTooManyOptions)
	}
	if escapedPath != "" && escapedPath != "/" {
		segments := strings.Split(strings.TrimPrefix(escapedPath, "/"), "/")
		path := make([]string, 0, len(segments))
		for _, segment := range segments {
			decoded, decodeErr := url.PathUnescape(segment)
			if decodeErr != nil || len(decoded) > 255 {
				return nil, nil, fmt.Errorf("%w: invalid Proxy-Uri path segment", ErrInvalidOSCOREMessage)
			}
			path = append(path, decoded)
		}
		query, err := parseProxyQuery(uri)
		if err != nil {
			return nil, nil, err
		}
		return removeDotSegments(path), query, nil
	}
	query, err := parseProxyQuery(uri)
	return nil, query, err
}

// removeDotSegments resolves "." and ".." path segments (RFC 3986, Section
// 5.2.4), including percent-encoded ones, because a Uri-Path option must not
// be "." or ".." (RFC 7252, Sections 5.10.1 and 6.4).
func removeDotSegments(segments []string) []string {
	// resolved reuses the backing array of segments: it never grows past the
	// segment being read, so no unread segment is overwritten.
	resolved := segments[:0]
	for i, segment := range segments {
		switch segment {
		case ".":
		case "..":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
		default:
			resolved = append(resolved, segment)
			continue
		}
		// a trailing dot segment leaves a trailing slash: "/a/b/.." -> "/a/"
		if i == len(segments)-1 {
			resolved = append(resolved, "")
		}
	}
	if len(resolved) == 1 && resolved[0] == "" {
		// "/" is the root path, which is encoded without Uri-Path options
		return nil
	}
	return resolved
}

func parseProxyQuery(uri *url.URL) ([]string, error) {
	if strings.Count(uri.RawQuery, "&") >= maxProxyURIComponents {
		return nil, fmt.Errorf("%w: Proxy-Uri query: %w", ErrInvalidOSCOREMessage, message.ErrTooManyOptions)
	}
	if uri.RawQuery != "" {
		queries := strings.Split(uri.RawQuery, "&")
		decodedQueries := make([]string, 0, len(queries))
		for _, query := range queries {
			decoded, decodeErr := url.PathUnescape(query)
			if decodeErr != nil || len(decoded) > 255 {
				return nil, fmt.Errorf("%w: invalid Proxy-Uri query component", ErrInvalidOSCOREMessage)
			}
			decodedQueries = append(decodedQueries, decoded)
		}
		return decodedQueries, nil
	} else if uri.ForceQuery {
		return []string{""}, nil
	}
	return nil, nil
}

// AuthorityURI returns the Proxy-Uri authority form required by RFC 8613.
func (t ProxyTarget) AuthorityURI() string {
	// Host is decoded, so a percent sign in it is encoded again (RFC 3986,
	// Section 2.4).
	host := strings.ReplaceAll(t.Host, "%", "%25")
	if t.Port != defaultProxyPort(t.Scheme) {
		host = net.JoinHostPort(host, t.Port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return t.Scheme + "://" + host
}

// Address returns a host:port suitable for dialing the target.
func (t ProxyTarget) Address() string {
	return net.JoinHostPort(t.Host, t.Port)
}

func defaultProxyPort(scheme string) string {
	if scheme == "coaps" {
		return "5684"
	}
	return "5683"
}

func normalizeProxyURI(options message.Options) (message.Options, error) {
	start, end, err := options.Find(message.ProxyURI)
	if err != nil {
		if errors.Is(err, message.ErrOptionNotFound) {
			return options, nil
		}
		return nil, fmt.Errorf("find Proxy-Uri option: %w", err)
	}
	if end-start != 1 {
		return nil, fmt.Errorf("%w: duplicate Proxy-Uri option", ErrInvalidOSCOREMessage)
	}
	for _, option := range options {
		switch option.ID {
		case message.URIHost, message.URIPort, message.URIPath, message.URIQuery, message.ProxyScheme:
			return nil, fmt.Errorf("%w: Proxy-Uri cannot be combined with Uri-* or Proxy-Scheme options", ErrInvalidOSCOREMessage)
		}
	}
	target, err := ParseProxyURI(string(options[start].Value))
	if err != nil {
		return nil, err
	}
	normalized := make(message.Options, 0, len(options)+len(target.Path)+len(target.Query))
	for _, option := range options {
		if option.ID != message.ProxyURI {
			normalized = append(normalized, message.Option{ID: option.ID, Value: append([]byte(nil), option.Value...)})
		}
	}
	normalized = append(normalized, message.Option{
		ID:    message.ProxyURI,
		Value: []byte(target.AuthorityURI()),
	})
	for _, segment := range target.Path {
		normalized = append(normalized, message.Option{ID: message.URIPath, Value: []byte(segment)})
	}
	for _, query := range target.Query {
		normalized = append(normalized, message.Option{ID: message.URIQuery, Value: []byte(query)})
	}
	sortOptions(normalized)
	return normalized, nil
}

func sortOptions(options message.Options) {
	for i := 1; i < len(options); i++ {
		for j := i; j > 0 && options[j].ID < options[j-1].ID; j-- {
			options[j], options[j-1] = options[j-1], options[j]
		}
	}
}
