package noresponse

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/stretchr/testify/require"
)

func TestIsNoResponseCodeSuppressesWholeClass(t *testing.T) {
	for _, tt := range []struct {
		name        string
		noRespValue uint32
		suppressed  []codes.Code
		sent        []codes.Code
	}{
		{
			name:        "2.xx",
			noRespValue: 2,
			// Continue is a 2.xx response that the Q-Block1 server sends.
			suppressed: []codes.Code{codes.Created, codes.Deleted, codes.Valid, codes.Changed, codes.Content, codes.Continue},
			sent:       []codes.Code{codes.BadRequest, codes.InternalServerError},
		},
		{
			name:        "4.xx",
			noRespValue: 8,
			// RequestEntityIncomplete, Conflict, UnprocessableEntity and
			// TooManyRequests are 4.xx responses of RFC 7959, RFC 8132 and
			// RFC 8516.
			suppressed: []codes.Code{
				codes.BadRequest, codes.Unauthorized, codes.BadOption, codes.Forbidden, codes.NotFound,
				codes.MethodNotAllowed, codes.NotAcceptable, codes.RequestEntityIncomplete, codes.Conflict,
				codes.PreconditionFailed, codes.RequestEntityTooLarge, codes.UnsupportedMediaType,
				codes.UnprocessableEntity, codes.TooManyRequests,
			},
			sent: []codes.Code{codes.Content, codes.InternalServerError},
		},
		{
			name:        "5.xx",
			noRespValue: 16,
			// HopLimitReached is the 5.xx response of RFC 8768.
			suppressed: []codes.Code{
				codes.InternalServerError, codes.NotImplemented, codes.BadGateway, codes.ServiceUnavailable,
				codes.GatewayTimeout, codes.ProxyingNotSupported, codes.HopLimitReached,
			},
			sent: []codes.Code{codes.Content, codes.BadRequest},
		},
		{
			name:        "2.xx and 5.xx",
			noRespValue: 18,
			suppressed:  []codes.Code{codes.Content, codes.Continue, codes.ServiceUnavailable, codes.HopLimitReached},
			sent:        []codes.Code{codes.BadRequest, codes.TooManyRequests},
		},
		{
			name:        "all classes",
			noRespValue: 26,
			suppressed: []codes.Code{
				codes.Content, codes.Continue, codes.BadRequest, codes.TooManyRequests,
				codes.ServiceUnavailable, codes.HopLimitReached,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, code := range tt.suppressed {
				require.ErrorIs(t, IsNoResponseCode(code, tt.noRespValue), ErrMessageNotInterested, "code %v", code)
			}
			for _, code := range tt.sent {
				require.NoError(t, IsNoResponseCode(code, tt.noRespValue), "code %v", code)
			}
		})
	}
}

func TestIsNoResponseCodeInterestedInAllResponses(t *testing.T) {
	for _, code := range []codes.Code{codes.Content, codes.Continue, codes.BadRequest, codes.HopLimitReached} {
		require.NoError(t, IsNoResponseCode(code, 0), "code %v", code)
	}
}

func TestIsNoResponseCodeKeepsNonResponses(t *testing.T) {
	// No-Response suppresses responses only, so an Empty Acknowledgement, a
	// request and a signaling message are never suppressed.
	for _, code := range []codes.Code{codes.Empty, codes.GET, codes.POST, codes.CSM, codes.Ping} {
		require.NoError(t, IsNoResponseCode(code, 26), "code %v", code)
	}
}
