package oscore

import (
	"errors"
	"fmt"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/stretchr/testify/require"
)

func TestErrorResponse(t *testing.T) {
	cause := errors.New("rejected")
	payload := []byte{1, 2}
	err := WithErrorResponse(cause, ErrorResponse{Code: codes.BadRequest, ContentFormat: message.AppEDHOCCBORSeq, Payload: payload})
	payload[0] = 9
	require.ErrorIs(t, err, cause)
	require.Equal(t, "rejected", err.Error())

	response, ok := ErrorResponseFrom(fmt.Errorf("wrapped: %w", err))
	require.True(t, ok)
	require.Equal(t, ErrorResponse{Code: codes.BadRequest, ContentFormat: message.AppEDHOCCBORSeq, Payload: []byte{1, 2}}, response)
	response.Payload[0] = 9
	response, _ = ErrorResponseFrom(err)
	require.Equal(t, []byte{1, 2}, response.Payload)

	for _, code := range []codes.Code{codes.Content, codes.Empty, 192} {
		_, ok = ErrorResponseFrom(WithErrorResponse(cause, ErrorResponse{Code: code}))
		require.False(t, ok, code)
	}
	for _, code := range []codes.Code{codes.BadRequest, codes.InternalServerError, 191} {
		_, ok = ErrorResponseFrom(WithErrorResponse(cause, ErrorResponse{Code: code}))
		require.True(t, ok, code)
	}
	_, ok = ErrorResponseFrom(cause)
	require.False(t, ok)
	require.Error(t, WithErrorResponse(nil, ErrorResponse{Code: codes.BadRequest}))
}

// TestErrorResponseFromHook: ProcessIncomingRequest returns the hook's error
// with its response, also when the hook's error is classified as internal.
func TestErrorResponseFromHook(t *testing.T) {
	for _, test := range []struct {
		cause    error
		internal bool
	}{
		{errors.New("rejected"), false},
		{ErrInvalidContext, true},
	} {
		processor, err := NewProcessor(ProcessorConfig{
			IncomingRequestHook: func(*Processor, message.Message) (message.Message, error) {
				return message.Message{}, WithErrorResponse(test.cause, ErrorResponse{
					Code: codes.BadRequest, ContentFormat: message.AppEDHOCCBORSeq, Payload: []byte{1},
				})
			},
		})
		require.NoError(t, err)
		option, err := OptionValue{PartialIV: []byte{1}, SenderID: []byte{2}, SenderIDSet: true}.MarshalBinary()
		require.NoError(t, err)
		_, _, _, err = processor.ProcessIncomingRequest(message.Message{
			Code:    codes.POST,
			Options: message.Options{{ID: message.OSCORE, Value: option}},
			Payload: []byte{0},
		})
		require.ErrorIs(t, err, test.cause)
		require.Equal(t, test.internal, IsInternalProcessingError(err))
		response, ok := ErrorResponseFrom(err)
		require.True(t, ok)
		require.Equal(t, codes.BadRequest, response.Code)
		require.Equal(t, []byte{1}, response.Payload)
	}
}

// TestCombinedRequestFailed: a failure after an IncomingRequestHook processed
// the EDHOC option of a request wraps ErrCombinedRequestFailed, and one of a
// request without the EDHOC option does not.
func TestCombinedRequestFailed(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{
		IncomingRequestHook: func(_ *Processor, request message.Message) (message.Message, error) {
			request.Options = request.Options.Remove(message.EDHOC)
			return request, nil
		},
	})
	require.NoError(t, err)
	value, err := OptionValue{PartialIV: []byte{1}, SenderID: []byte{1}, SenderIDSet: true}.MarshalBinary()
	require.NoError(t, err)
	for _, edhocOption := range []bool{true, false} {
		options := message.Options{{ID: message.OSCORE, Value: value}}
		if edhocOption {
			options = append(options, message.Option{ID: message.EDHOC})
		}
		_, _, _, err = processor.ProcessIncomingRequest(message.Message{Code: codes.POST, Options: options, Payload: []byte{0xaa}})
		require.ErrorIs(t, err, ErrNoSecurityContext)
		require.Equal(t, edhocOption, errors.Is(err, ErrCombinedRequestFailed))
		require.Equal(t, codes.Unauthorized, ProcessingErrorCode(err))
	}
}
