package dtls

import (
	"crypto/x509"
	"slices"

	piondtls "github.com/pion/dtls/v3"
)

// DTLSClientOptions holds DTLS client-side configuration options for use with
// Dial. It wraps the options-based API of pion/dtls, keeping
// pion/dtls option types out of go-coap function signatures.
type DTLSClientOptions struct {
	opts                     []piondtls.ClientOption
	skipHostnameVerification bool
	hasVerifyCallback        bool
}

// NewDTLSClientOptions creates a DTLSClientOptions from the provided pion/dtls
// ClientOption values (e.g. piondtls.WithPSK, piondtls.WithCertificates, …).
//
// Most pion/dtls options implement the shared piondtls.Option interface, which
// satisfies both ServerOption and ClientOption, so they can be passed here
// directly.
// The opts slice is copied, so later changes to it do not affect the result.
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
// A resumed session runs VerifyConnection but not VerifyPeerCertificate, and
// the client session cache is keyed by the remote address and the
// ServerName: with a SessionStore, check the identity with
// WithVerifyConnection, and give targets that share an address but not an
// identity their own ServerName or SessionStore.
//
// Passing piondtls.WithVerifyPeerCertificate directly to
// NewDTLSClientOptions does not change the ServerName handling, because pion
// options are opaque; combine it with WithoutHostnameVerification if needed.
func (o DTLSClientOptions) WithVerifyPeerCertificate(fn func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error) DTLSClientOptions {
	o.opts = append(slices.Clip(o.opts), piondtls.WithVerifyPeerCertificate(fn))
	o.hasVerifyCallback = o.hasVerifyCallback || fn != nil
	return o
}

// WithVerifyConnection sets the connection verification callback
// (piondtls.WithVerifyConnection) and marks the peer identity as checked by
// the caller, with the same effect on the ServerName and SNI as
// WithVerifyPeerCertificate. The callback must verify the peer identity.
func (o DTLSClientOptions) WithVerifyConnection(fn func(*piondtls.State) error) DTLSClientOptions {
	o.opts = append(slices.Clip(o.opts), piondtls.WithVerifyConnection(fn))
	o.hasVerifyCallback = o.hasVerifyCallback || fn != nil
	return o
}

// DTLSClientConfig is a type constraint accepted by Dial.
// It allows callers to pass either the legacy *piondtls.Config
// (backward-compatible) or the recommended DTLSClientOptions wrapper
// (built via NewDTLSClientOptions).
type DTLSClientConfig interface {
	*piondtls.Config | DTLSClientOptions
}
