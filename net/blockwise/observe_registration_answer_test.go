package blockwise

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A reassembled response answers a registration if its first block does,
// whether the rest is fetched with the token of the registration or, for a
// notification, with a token of its own.
func TestReassembledResponseAnswersRegistrationAsItsFirstBlock(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	token := message.Token("observed")
	for _, tt := range []struct{ notification, restWhole bool }{{}, {notification: true}, {notification: true, restWhole: true}} {
		for _, answers := range []bool{false, true} {
			t.Run(fmt.Sprintf("notification=%t/restWhole=%t/answers=%t", tt.notification, tt.restWhole, answers), func(t *testing.T) {
				cc := newTestClient()
				bw := New(cc, time.Minute, func(err error) { t.Error(err) }, func(message.Token) (*pool.Message, bool) {
					request := cc.AcquireMessage(context.Background())
					request.SetCode(codes.GET)
					request.SetToken(token)
					request.SetObserve(0)
					return request, true
				})
				var delivered []bool
				receive := func(resp *pool.Message) *pool.Message {
					w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
					bw.HandleWithResult(w, resp, SZX16, 1152, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
						func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
							delivered = append(delivered, r.AnswersRegistration())
						})
					return w.Message()
				}
				first := blockOf(t, body, token, 0)
				if tt.notification {
					first.SetObserve(5)
				}
				first.SetMatchedByMessageID(true)
				first.SetAnswersRegistration(answers)
				next := receive(first)
				require.Equal(t, codes.GET, next.Code(), "the rest of the response is fetched")
				require.Empty(t, delivered)
				last := blockOf(t, body, next.Token(), 1)
				if tt.restWhole {
					// The server answers with the representation in one message.
					last.Remove(message.Block2)
				}
				last.SetMatchedByMessageID(true)
				receive(last)
				require.Equal(t, []bool{answers}, delivered)
			})
		}
	}
}

// endingExchange is the Do of an exchange that ends while a response verified
// with it is handled.
type endingExchange struct{ returned bool }

func (e *endingExchange) Returned() bool { return e.returned }

// A block of a late notification that answers no request in flight anymore, as
// it is found once the observation was looked up, fetches nothing: that
// observation may be a later one with the token.
func TestLateBlockOfReleasedExchangeFetchesNothing(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	token := message.Token("observed")
	for _, ends := range []bool{false, true} {
		t.Run(fmt.Sprintf("ends=%t", ends), func(t *testing.T) {
			cc := newTestClient()
			exchange := &endingExchange{}
			bw := New(cc, time.Minute, func(err error) { t.Error(err) }, func(message.Token) (*pool.Message, bool) {
				exchange.returned = ends
				request := cc.AcquireMessage(context.Background())
				request.SetCode(codes.GET)
				request.SetToken(token)
				request.SetObserve(0)
				return request, true
			})
			deregistration := cc.AcquireMessage(context.Background())
			deregistration.SetCode(codes.GET)
			deregistration.SetToken(token)
			deregistration.SetObserve(1)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			passedOn := 0
			var reply codes.Code
			_, err := bw.Do(deregistration, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
				late := blockOf(t, body, token, 0)
				late.SetObserve(5)
				late.SetContext(observationinstance.WithExchange(context.Background(), exchange))
				w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
				bw.HandleWithResult(w, late, SZX16, 1152, remote,
					func(*responsewriter.ResponseWriter[*testClient], *pool.Message) { passedOn++ })
				reply = w.Message().Code()
				return nil, context.Canceled
			})
			require.ErrorIs(t, err, context.Canceled)
			if ends {
				require.NotEqual(t, codes.GET, reply)
				require.Equal(t, 1, passedOn, "it goes on as received")
				return
			}
			require.Equal(t, codes.GET, reply, "the rest is fetched")
			require.Zero(t, passedOn)
		})
	}
}

// A block other than the first of a late notification is dropped, not added to
// the response to the deregistration that is received in blocks on the same
// token.
func TestLateBlockOfNotificationIsNotAddedToResponseToDeregistration(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	notified := bytes.Repeat([]byte("fedcba9876543210"), 2)
	token := message.Token("observed")
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, func(message.Token) (*pool.Message, bool) {
		request := cc.AcquireMessage(context.Background())
		request.SetCode(codes.GET)
		request.SetToken(token)
		request.SetObserve(0)
		return request, true
	})
	deregistration := cc.AcquireMessage(context.Background())
	deregistration.SetCode(codes.GET)
	deregistration.SetToken(token)
	deregistration.SetObserve(1)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	var delivered [][]byte
	receive := func(resp *pool.Message) codes.Code {
		w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		bw.HandleWithResult(w, resp, SZX16, 1152, remote,
			func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				got, err := r.ReadBody()
				require.NoError(t, err)
				delivered = append(delivered, got)
			})
		return w.Message().Code()
	}
	_, err := bw.Do(deregistration, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
		require.Equal(t, codes.GET, receive(blockOf(t, body, token, 0)), "the rest of the response is fetched")
		late := blockOf(t, notified, token, 1)
		late.SetObserve(5)
		receive(late)
		require.Empty(t, delivered)
		receive(blockOf(t, body, token, 1))
		return nil, context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, [][]byte{body}, delivered)
}

// registrationAnswerTest is a client that observes with token.
type registrationAnswerTest struct {
	t         *testing.T
	bw        *BlockWise[*testClient]
	cc        *testClient
	token     message.Token
	remote    net.Addr
	delivered []string
}

func newRegistrationAnswerTest(t *testing.T) *registrationAnswerTest {
	c := &registrationAnswerTest{
		t: t, cc: newTestClient(), token: message.Token("observed"),
		remote: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
	}
	c.bw = New(c.cc, time.Minute, func(err error) { t.Error(err) }, func(message.Token) (*pool.Message, bool) {
		return c.request(0), true
	})
	return c
}

func (c *registrationAnswerTest) request(observe uint32) *pool.Message {
	request := c.cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(c.token)
	request.SetObserve(observe)
	return request
}

// receive returns the request for the next block that the client sends once it
// received resp, if any. A response delivered is recorded with whether it
// answers a registration.
func (c *registrationAnswerTest) receive(resp *pool.Message) *pool.Message {
	w := responsewriter.New(c.cc.AcquireMessage(context.Background()), c.cc)
	c.bw.HandleWithResult(w, resp, SZX16, 1152, c.remote,
		func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			got, err := r.ReadBody()
			require.NoError(c.t, err)
			c.delivered = append(c.delivered, fmt.Sprintf("%s answers=%t observe=%t",
				got, r.AnswersRegistration(), r.HasOption(message.Observe)))
		})
	return w.Message()
}

func (c *registrationAnswerTest) block(body, etag string, num int64) *pool.Message {
	msg := blockOf(c.t, []byte(body), c.token, num)
	if etag != "" {
		require.NoError(c.t, msg.SetETag([]byte(etag)))
	}
	return msg
}

// first is the piggybacked first block of a response.
func (c *registrationAnswerTest) first(body, etag string, answersRegistration bool) *pool.Message {
	msg := c.block(body, etag, 0)
	msg.SetMatchedByMessageID(true)
	msg.SetAnswersRegistration(answersRegistration)
	return msg
}

// deregister calls receive while a Do waits for the response to its
// deregistration.
func (c *registrationAnswerTest) deregister(receive func()) {
	_, err := c.bw.Do(c.request(1), SZX16, 1152, c.remote, func(*pool.Message) (*pool.Message, error) {
		receive()
		return nil, context.Canceled
	})
	require.ErrorIs(c.t, err, context.Canceled)
}

const (
	refreshedRepresentation    = "refreshed-first-refreshed-rest"
	deregisteredRepresentation = "deregistered-1st-deregistered-2nd"
)

// The response to a deregistration in blocks takes the place of an unfinished
// one to a refresh of the registration, without Observe, on the same token.
func TestResponseToDeregistrationReplacesThatToRefresh(t *testing.T) {
	for _, tt := range []struct{ name, refreshed, deregistered string }{
		{name: "no ETag"},
		{name: "same ETag", refreshed: "a", deregistered: "a"},
		{name: "other ETag", refreshed: "a", deregistered: "b"},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%t", tt.name, separate), func(t *testing.T) {
				c := newRegistrationAnswerTest(t)
				late := c.receive(c.first(refreshedRepresentation, tt.refreshed, true))
				require.Equal(t, codes.GET, late.Code(), "the rest of the response to the refresh is fetched")
				require.True(t, ContinuationAnswersRegistration(late.Context()))
				require.False(t, ContinuationReplaced(late.Context()))
				c.deregister(func() {
					first := c.first(deregisteredRepresentation, tt.deregistered, false)
					first.SetMatchedByMessageID(!separate)
					next := c.receive(first)
					require.Equal(t, codes.GET, next.Code())
					require.False(t, ContinuationAnswersRegistration(next.Context()))
					require.True(t, ContinuationReplaced(late.Context()))
					// The reply to the request for the rest of the other response.
					rest := c.block(refreshedRepresentation, tt.refreshed, 1)
					rest.SetMatchedByMessageID(true)
					rest.SetAnswersRegistration(ContinuationAnswersRegistration(late.Context()))
					c.receive(rest)
					require.Empty(t, c.delivered)
					c.receive(c.block(deregisteredRepresentation, tt.deregistered, 1))
					c.receive(c.block(deregisteredRepresentation, tt.deregistered, 2))
				})
				require.Equal(t, []string{deregisteredRepresentation + " answers=false observe=false"}, c.delivered)
			})
		}
	}
}

// A duplicate of the first block of the response to a deregistration does not
// start that response again.
func TestDuplicateFirstBlockKeepsResponseToDeregistration(t *testing.T) {
	c := newRegistrationAnswerTest(t)
	c.deregister(func() {
		for _, num := range []int64{0, 1, 0, 2} {
			c.receive(c.block(deregisteredRepresentation, "a", num))
		}
	})
	require.Equal(t, []string{deregisteredRepresentation + " answers=false observe=false"}, c.delivered)
}

// A separate reply to a request for the rest of the response to a refresh
// completes that response, also while a deregistration is in flight: it does
// not start the response to the deregistration.
func TestRestOfResponseToRefreshIsNotResponseToDeregistration(t *testing.T) {
	c := newRegistrationAnswerTest(t)
	c.receive(c.first(refreshedRepresentation, "a", true))
	c.deregister(func() {
		c.receive(c.block(refreshedRepresentation, "a", 1))
	})
	require.Equal(t, []string{refreshedRepresentation + " answers=true observe=false"}, c.delivered)
}

// A response to a refresh that starts again, as its representation changed, is
// still that to the refresh, whatever its new first block tells.
func TestRestartedResponseAnswersRegistrationAsItsFirstBlock(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("observe=%t", observe), func(t *testing.T) {
			c := newRegistrationAnswerTest(t)
			first := c.first(refreshedRepresentation, "a", true)
			if observe {
				first.SetObserve(5)
			}
			next := c.receive(first)
			receive := func(num int64) {
				msg := c.block(deregisteredRepresentation, "b", num)
				msg.SetToken(next.Token())
				msg.SetMatchedByMessageID(true)
				next = c.receive(msg)
			}
			finish := func() {
				for num := range int64(3) {
					receive(num)
				}
			}
			receive(1)
			require.Equal(t, codes.GET, next.Code(), "the first block is requested again")
			require.Empty(t, c.delivered)
			if observe {
				// Fetched with a token of its own, it does not concern a
				// deregistration.
				c.deregister(finish)
			} else {
				finish()
			}
			require.Equal(t, []string{fmt.Sprintf("%s answers=true observe=%t", deregisteredRepresentation, observe)}, c.delivered)
		})
	}
}

func TestContinuationAnswersRegistrationWithoutTransfer(t *testing.T) {
	require.False(t, ContinuationAnswersRegistration(nil)) //nolint:staticcheck // A message may have no context.
	require.False(t, ContinuationAnswersRegistration(context.Background()))
	require.False(t, ContinuationAnswersRegistration(context.WithValue(context.Background(), continuationTransferKey{}, (*messageGuard)(nil))))
}
