package client

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// A deregistration that is refused before the application handles it leaves the
// observation as it was: its notifications are still sent, protected. With any
// other answer the observation ends.
func TestOSCOREObservationAfterAnswerToDeregistration(t *testing.T) {
	const key = "t"
	token := message.Token(key)
	for _, test := range []struct {
		code  codes.Code
		keeps bool
	}{
		{code: codes.BadOption, keeps: true},
		{code: codes.RequestEntityIncomplete, keeps: true},
		{code: codes.RequestEntityTooLarge, keeps: true},
		{code: codes.TooManyRequests, keeps: true},
		{code: codes.ServiceUnavailable, keeps: true},
		{code: codes.Content},
		{code: codes.NotFound},
		{code: codes.InternalServerError},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v separate=%t", test.code, separate), func(t *testing.T) {
				peer, server, processor := newNotSentTestContexts(t)
				registration, clientExchange := notSentTestExchangeOf(t, peer, server, 0)
				registration.binding.arrival = 1
				deregistration := notSentTestPendingOf(t, peer, server, 1)
				deregistration.binding.arrival = 2
				cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
				cc.oscoreMu.Lock()
				cc.storeObservationLocked(key, registration.binding)
				cc.protectedTokensLocked().SetPending(key, deregistration, time.Now())
				cc.oscoreMu.Unlock()
				stateAndObserved := func() (protectedtokens.State, bool) {
					cc.oscoreMu.Lock()
					defer cc.oscoreMu.Unlock()
					state, _ := cc.protectedTokensLocked().Get(key, time.Now())
					_, observed := cc.oscoreObservations[key]
					return state, observed
				}

				answer := newNotSentTestResponse(-1)
				answer.SetCode(test.code)
				if separate {
					notSent, err := cc.protectSeparateResponse(answer, key, protectedtokens.Pending, deregistration)
					require.NoError(t, err)
					// It is not sent at first, and the deregistration waits again.
					notSent()
					state, observed := stateAndObserved()
					require.Equal(t, protectedtokens.Pending, state)
					require.True(t, observed)
					answer = newNotSentTestResponse(-1)
					answer.SetCode(test.code)
					_, err = cc.protectSeparateResponse(answer, key, protectedtokens.Pending, deregistration)
					require.NoError(t, err)
				} else {
					ctx := context.WithValue(context.Background(), udpOSCORERequestContextKey{}, deregistration.binding)
					require.NoError(t, cc.protectResponseForRequestData(ctx, token, 1, true, answer))
					cc.endPendingOSCOREResponse(token, deregistration.binding.exchange, true)
				}
				require.True(t, answer.HasOption(message.OSCORE))

				notification := newNotSentTestResponse(2)
				_, err := cc.protectObservationResponse(notification)
				state, observed := stateAndObserved()
				require.Equal(t, test.keeps, observed)
				if !test.keeps {
					require.ErrorIs(t, err, oscore.ErrOSCORERequired)
					require.Equal(t, protectedtokens.Ended, state)
					return
				}
				require.NoError(t, err)
				require.Equal(t, protectedtokens.Unknown, state)
				outer, err := udpPoolMessageToOSCOREMessage(notification)
				require.NoError(t, err)
				_, err = peer.UnprotectResponse(outer, clientExchange)
				require.NoError(t, err, "the notification is protected for the registration")
			})
		}
	}
}
