package dtls

import (
	"crypto/x509"
	"errors"
	"slices"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
)

// DTLSClientOptions holds DTLS client-side configuration options for use with
// Dial. It wraps the options-based API of pion/dtls v3, keeping
// pion/dtls option types out of go-coap function signatures. Unlike
// DTLSv4ClientOptions, it lets an empty piondtls.WithServerName("") turn the
// hostname check off; see NewDTLSClientOptions.
//
// Deprecated: pion/dtls v3 support will be removed in a future major version;
// use DTLSv4ClientOptions (NewDTLSv4ClientOptions) with pion/dtls/v4.
type DTLSClientOptions struct {
	opts                     []piondtls.ClientOption
	skipHostnameVerification bool
	// The two callback kinds are tracked separately, so that replacing one
	// of them does not depend on the other.
	hasVerifyPeerCertificate bool
	hasVerifyConnection      bool
	// err is set by a method given an invalid argument; Dial returns it.
	err error
}

var (
	errNilVerifyPeerCertificate = errors.New("dtls: DTLSClientOptions.WithVerifyPeerCertificate requires a non-nil callback")
	errNilVerifyConnection      = errors.New("dtls: DTLSClientOptions.WithVerifyConnection requires a non-nil callback")
)

// hasVerifyCallback reports whether the caller set a verification callback
// through the methods of o, which then checks the peer identity.
func (o DTLSClientOptions) hasVerifyCallback() bool {
	return o.hasVerifyPeerCertificate || o.hasVerifyConnection
}

// NewDTLSClientOptions creates a DTLSClientOptions from the provided pion/dtls
// v3 ClientOption values (e.g. piondtls.WithPSK, piondtls.WithCertificates, …).
//
// Most pion/dtls options implement the shared piondtls.Option interface, which
// satisfies both ServerOption and ClientOption, so they can be passed here
// directly.
// The opts slice is copied, so later changes to it do not affect the result.
//
// Dial sets the dialled host as the server name before these options, so a
// piondtls.WithServerName among them replaces it, and an empty
// piondtls.WithServerName("") turns the hostname check off. The pion/dtls/v4
// options (NewDTLSv4ClientOptions) do not allow this; use their
// WithServerName and WithoutHostnameVerification.
//
// Deprecated: pion/dtls v3 support will be removed in a future major version;
// use NewDTLSv4ClientOptions with pion/dtls/v4.
func NewDTLSClientOptions(opts ...piondtls.ClientOption) DTLSClientOptions {
	return DTLSClientOptions{opts: slices.Clone(opts)}
}

// WithoutHostnameVerification disables server certificate hostname
// verification in Dial. Certificate chain verification remains enabled unless
// disabled separately in the Pion options. This also disables SNI, even if a
// server name was supplied with piondtls.WithServerName. Without hostname
// verification, any certificate trusted by the configured roots can identify
// the server.
//
// A caller that checks the peer identity itself does not need this: use
// WithVerifyPeerCertificate or WithVerifyConnection instead, which keep an
// explicit piondtls.WithServerName verified.
func (o DTLSClientOptions) WithoutHostnameVerification() DTLSClientOptions {
	o.skipHostnameVerification = true
	return o
}

// WithVerifyPeerCertificate sets the peer certificate verification callback
// (piondtls.WithVerifyPeerCertificate) and marks the peer identity as
// checked by the caller: Dial then does not derive the ServerName from the
// dial target, and sends no SNI unless piondtls.WithServerName is given.
// The callback must verify the peer identity; otherwise any certificate that
// chains to the configured roots is accepted. This suits certificates that
// carry no matching SAN, such as OCF / iotivity-lite device certificates
// identified by CN "uuid:<device-id>". Chain verification against the
// configured roots stays enabled unless InsecureSkipVerify is set, and a
// ServerName set with piondtls.WithServerName is still verified unless
// InsecureSkipVerify or WithoutHostnameVerification is used.
//
// With a SessionStore (pion/dtls v3, DTLS 1.2), the client calls
// VerifyPeerCertificate with the cached server certificates before it offers
// to resume a session; an error makes it skip the cached session and run a
// full handshake, which calls the callback again with the certificates the
// server sends. A resumed handshake does not call VerifyPeerCertificate
// again, but VerifyConnection runs on every handshake, resumed or not, with
// the state of the connection being established. The client session cache is
// keyed by the remote address and the ServerName, so give targets that share
// an address but not an identity their own ServerName or SessionStore.
//
// A nil fn is an error: Dial then fails without dialling, even if an
// earlier call set a callback.
//
// Passing piondtls.WithVerifyPeerCertificate directly to
// NewDTLSClientOptions does not change the ServerName handling, because pion
// options are opaque; combine it with WithoutHostnameVerification if needed.
func (o DTLSClientOptions) WithVerifyPeerCertificate(fn func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error) DTLSClientOptions {
	if fn == nil {
		o.hasVerifyPeerCertificate = false
		if o.err == nil {
			o.err = errNilVerifyPeerCertificate
		}
		return o
	}
	o.opts = append(slices.Clip(o.opts), piondtls.WithVerifyPeerCertificate(fn))
	o.hasVerifyPeerCertificate = true
	return o
}

// WithVerifyConnection sets the connection verification callback
// (piondtls.WithVerifyConnection) and marks the peer identity as checked by
// the caller, with the same effect on the ServerName and SNI as
// WithVerifyPeerCertificate. The callback must verify the peer identity. It
// also runs on a resumed session (see WithVerifyPeerCertificate). A nil fn
// is an error: Dial then fails without dialling.
func (o DTLSClientOptions) WithVerifyConnection(fn func(*piondtls.State) error) DTLSClientOptions {
	if fn == nil {
		o.hasVerifyConnection = false
		if o.err == nil {
			o.err = errNilVerifyConnection
		}
		return o
	}
	o.opts = append(slices.Clip(o.opts), piondtls.WithVerifyConnection(fn))
	o.hasVerifyConnection = true
	return o
}

// DTLSv4ClientOptions holds DTLS client-side configuration options of
// pion/dtls/v4 for use with Dial. It keeps pion/dtls option types out of
// go-coap function signatures.
type DTLSv4ClientOptions struct {
	opts                     []piondtlsv4.ClientOption
	serverName               string
	skipHostnameVerification bool
}

// NewDTLSv4ClientOptions creates a DTLSv4ClientOptions from the provided
// pion/dtls/v4 ClientOption values (e.g. piondtlsv4.WithPSK,
// piondtlsv4.WithCertificates, piondtlsv4.WithConnectionID, …).
//
// Most pion/dtls options implement the shared piondtlsv4.Option interface,
// which satisfies both ServerOption and ClientOption, so they can be passed
// here directly. Invalid options are reported by Dial.
//
// Dial sets the server name itself, after these options: a
// piondtlsv4.WithServerName passed here has no effect. Use WithServerName to
// verify the server against another name than the dialled host, and
// WithoutHostnameVerification to turn the hostname check off.
// The opts slice is copied, so later changes to it do not affect the result.
func NewDTLSv4ClientOptions(opts ...piondtlsv4.ClientOption) DTLSv4ClientOptions {
	return DTLSv4ClientOptions{opts: slices.Clone(opts)}
}

// WithServerName sets the name that Dial sends as SNI and verifies the server
// certificate against, in place of the host of the dialled address. An empty
// name restores the default: the dialled host. It does not turn the hostname
// check off; use WithoutHostnameVerification for that.
func (o DTLSv4ClientOptions) WithServerName(name string) DTLSv4ClientOptions {
	o.serverName = name
	return o
}

// WithoutHostnameVerification disables server certificate hostname
// verification in Dial. Certificate chain verification remains enabled unless
// disabled separately in the Pion options (piondtlsv4.WithInsecureSkipVerify,
// optionally with an own piondtlsv4.WithVerifyPeerCertificate or
// piondtlsv4.WithVerifyConnection check, as for certificates without a
// subject alternative name). This also disables SNI, even if a server name was
// set with WithServerName; for a server that needs SNI, keep WithServerName and
// use piondtlsv4.WithInsecureSkipVerify with an own verification callback
// instead. Without hostname verification, any certificate trusted by the
// configured roots can identify the server.
//
// With a SessionStore (piondtlsv4.WithSessionStore), pion keys the client
// session cache by the remote address and the ServerName (address + "_" +
// ServerName). The ServerName is empty here, so the key depends only on the
// address: give targets that share an address but not an identity their own
// SessionStore.
func (o DTLSv4ClientOptions) WithoutHostnameVerification() DTLSv4ClientOptions {
	o.skipHostnameVerification = true
	return o
}

// DTLSClientConfig is a type constraint accepted by Dial.
// It allows callers to pass DTLSv4ClientOptions (built via
// NewDTLSv4ClientOptions, recommended), or, for backward compatibility, the
// deprecated pion/dtls v3 configurations: *piondtls.Config or
// DTLSClientOptions (built via NewDTLSClientOptions). The pion/dtls v3 members
// will be removed in a future major version.
type DTLSClientConfig interface {
	*piondtls.Config | DTLSClientOptions | DTLSv4ClientOptions
}
