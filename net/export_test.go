package net

import (
	"context"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
)

// WriteStreamForTest runs the stream write of WriteWithContext without the
// checks that precede it.
func (c *Conn) WriteStreamForTest(ctx context.Context, data []byte) error {
	return c.writeStreamWithContext(ctx, data)
}

// RequestNotSentForTestError is the error of a write that sent nothing.
type RequestNotSentForTestError = requestnotsent.Error
