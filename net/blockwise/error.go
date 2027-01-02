package blockwise

import (
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
)

var (
	// ErrBlockNumberExceedLimit block number exceeded the limit 1,048,576
	ErrBlockNumberExceedLimit = blocks.ErrBlockNumberExceedLimit

	// ErrBlockInvalidSize block has invalid size
	ErrBlockInvalidSize = blocks.ErrBlockInvalidSize

	// ErrInvalidOptionBlock2 message has invalid value of Block2
	ErrInvalidOptionBlock2 = blocks.ErrInvalidOptionBlock2

	// ErrInvalidOptionBlock1 message has invalid value of Block1
	ErrInvalidOptionBlock1 = blocks.ErrInvalidOptionBlock1

	// ErrInvalidResponseCode response code has invalid value
	ErrInvalidResponseCode = errors.New("response code has invalid value")

	// ErrInvalidPayloadSize invalid payload size
	ErrInvalidPayloadSize = errors.New("invalid payload size")

	// ErrInvalidSZX invalid block-wise transfer szx
	ErrInvalidSZX = blocks.ErrInvalidSZX

	// ErrRequestEntityIncomplete request body is missing blocks
	ErrRequestEntityIncomplete = errors.New("request entity incomplete")

	// ErrBlock2ETagMismatch indicates that the blocks of a response received
	// in Block2 blocks may come from different representations: the ETag, its
	// presence or the response code changed between blocks in a way the
	// transfer cannot recover from by starting again, or, when an ETag is
	// required (see BlockWise.SetRequireBlock2ETag), a 2.05 (Content) block
	// lacks one (RFC 7959 section 2.4). It wraps ErrRequestEntityIncomplete.
	ErrBlock2ETagMismatch = fmt.Errorf("%w: Block2 response blocks of different representations", ErrRequestEntityIncomplete)

	// ErrMixedProtectionBlock1Transfer indicates that a Block1 transfer mixes
	// protected and plaintext request blocks. A later request block of the other
	// kind finds no transfer and is reported as ErrRequestEntityIncomplete, or as
	// ErrRequestEntityTooLarge when it exceeds the size limit, and a first one
	// starts its own transfer. Handle reports this error only if that lookup
	// fails to keep them apart.
	ErrMixedProtectionBlock1Transfer = errors.New("Block1 transfer mixes protected and plaintext messages")

	// ErrMixedProtectionBlock2Transfer indicates that a response received in
	// Block2 blocks mixes protected and plaintext blocks. It wraps
	// ErrRequestEntityIncomplete.
	ErrMixedProtectionBlock2Transfer = fmt.Errorf("%w: Block2 transfer mixes protected and plaintext messages", ErrRequestEntityIncomplete)

	// ErrBlock1TransferIdentityMismatch indicates that a Block1 transfer mixes
	// requests authenticated under different OSCORE identities. Like
	// ErrMixedProtectionBlock1Transfer it guards against a wrong lookup.
	ErrBlock1TransferIdentityMismatch = errors.New("Block1 transfer uses different OSCORE identities")

	// ErrBlock2TransferIdentityMismatch indicates that a Block2 continuation
	// tried to read a response stored for another OSCORE identity. Handle
	// regenerates the representation as described in RFC 7959 section 2.4.
	ErrBlock2TransferIdentityMismatch = errors.New("Block2 transfer uses different OSCORE identities")

	// ErrRequestEntityTooLarge request body exceeds the size limit
	ErrRequestEntityTooLarge = blocks.ErrRequestEntityTooLarge
)
