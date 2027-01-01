// Package unverifiedresponse marks a received response that has to be protected
// with OSCORE, but is handed to block-wise transfer before OSCORE verified it.
package unverifiedresponse

import (
	"context"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
)

// contextKey is the key of a bool that tells whether OSCORE refuses the
// response, see WithRefused.
type contextKey struct{ connctx.MessageKey }

// With returns ctx, or the background context when it is nil, marked as the
// context of a response that is not verified yet.
func With(ctx context.Context) context.Context {
	return with(ctx, false)
}

// WithRefused is With for a response that comes without OSCORE protection and
// that OSCORE will refuse, as it is not an error that may come unprotected (RFC
// 8613 section 8.3).
func WithRefused(ctx context.Context) context.Context {
	return with(ctx, true)
}

func with(ctx context.Context, refused bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextKey{}, refused)
}

// Is reports whether ctx is marked by With or WithRefused.
func Is(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, marked := ctx.Value(contextKey{}).(bool)
	return marked
}

// Refused reports whether ctx is marked by WithRefused.
func Refused(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	refused, _ := ctx.Value(contextKey{}).(bool)
	return refused
}
