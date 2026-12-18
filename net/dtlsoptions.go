package net

import (
	"slices"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
)

// DTLSServerOptions holds DTLS server-side configuration options for use with
// NewDTLSListener. It wraps the options-based API of pion/dtls v3,
// keeping pion/dtls option types out of go-coap function signatures.
//
// Deprecated: pion/dtls v3 support will be removed in a future major version;
// use DTLSv4ServerOptions (NewDTLSv4ServerOptions) with pion/dtls/v4.
type DTLSServerOptions struct {
	opts []piondtls.ServerOption
}

// NewDTLSServerOptions creates a DTLSServerOptions from the provided pion/dtls
// v3 ServerOption values (e.g. piondtls.WithPSK, piondtls.WithCertificates, …).
//
// Most pion/dtls options implement the shared piondtls.Option interface, which
// satisfies both ServerOption and ClientOption, so they can be passed here
// directly. Server-only options such as piondtls.WithClientAuth are also
// accepted.
// The opts slice is copied, so later changes to it do not affect the result.
//
// Deprecated: pion/dtls v3 support will be removed in a future major version;
// use NewDTLSv4ServerOptions with pion/dtls/v4.
func NewDTLSServerOptions(opts ...piondtls.ServerOption) DTLSServerOptions {
	return DTLSServerOptions{opts: slices.Clone(opts)}
}

// DTLSv4ServerOptions holds DTLS server-side configuration options of
// pion/dtls/v4 for use with NewDTLSListener, ListenAndServeDTLS and
// ListenAndServeDTLSWithOptions. It keeps pion/dtls option types out of
// go-coap function signatures.
type DTLSv4ServerOptions struct {
	opts []piondtlsv4.ServerOption
}

// NewDTLSv4ServerOptions creates a DTLSv4ServerOptions from the provided
// pion/dtls/v4 ServerOption values (e.g. piondtlsv4.WithPSK,
// piondtlsv4.WithCertificates, piondtlsv4.WithConnectionID, …).
//
// Most pion/dtls options implement the shared piondtlsv4.Option interface,
// which satisfies both ServerOption and ClientOption, so they can be passed
// here directly. Server-only options such as piondtlsv4.WithClientAuth are
// also accepted. Invalid options are reported by NewDTLSListener.
// The opts slice is copied, so later changes to it do not affect the result.
func NewDTLSv4ServerOptions(opts ...piondtlsv4.ServerOption) DTLSv4ServerOptions {
	return DTLSv4ServerOptions{opts: slices.Clone(opts)}
}

// DTLSServerConfig is a type constraint accepted by NewDTLSListener,
// ListenAndServeDTLS and ListenAndServeDTLSWithOptions.
// It allows callers to pass DTLSv4ServerOptions (built via
// NewDTLSv4ServerOptions, recommended), or, for backward compatibility, the
// deprecated pion/dtls v3 configurations: *piondtls.Config or
// DTLSServerOptions (built via NewDTLSServerOptions). The pion/dtls v3 members
// will be removed in a future major version.
type DTLSServerConfig interface {
	*piondtls.Config | DTLSServerOptions | DTLSv4ServerOptions
}
