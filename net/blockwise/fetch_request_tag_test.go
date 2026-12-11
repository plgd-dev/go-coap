package blockwise

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// The continuations of FETCH notifications, sent with a new token and without
// a payload (RFC 7959 section 2.6), select the notification of the
// observation whose registration carried their Request-Tag (RFC 9175 section
// 3.3), also when other FETCH observations of the resource match them. A
// continuation with a Request-Tag still continues an observation registered
// without one, but never one registered with another Request-Tag, which is
// another request.
func TestFetchNotificationContinuationSelectsItsObservationByRequestTag(t *testing.T) {
	type registration struct {
		token message.Token
		query string
		tag   []byte
	}
	for _, test := range []struct {
		name          string
		registrations []registration
		continuation  []byte
		want          int
	}{
		{
			name:          "first of two tagged observations",
			registrations: []registration{{message.Token{0x01}, "a", []byte("t1")}, {message.Token{0x02}, "b", []byte("t2")}},
			continuation:  []byte("t1"),
			want:          0,
		},
		{
			name:          "second of two tagged observations",
			registrations: []registration{{message.Token{0x01}, "a", []byte("t1")}, {message.Token{0x02}, "b", []byte("t2")}},
			continuation:  []byte("t2"),
			want:          1,
		},
		{
			name:          "tagged observation beside an untagged one",
			registrations: []registration{{message.Token{0x01}, "a", nil}, {message.Token{0x02}, "b", []byte("t2")}},
			continuation:  []byte("t2"),
			want:          1,
		},
		{
			name:          "untagged observation",
			registrations: []registration{{message.Token{0x01}, "a", nil}},
			continuation:  []byte("t1"),
			want:          0,
		},
		{
			name:          "observation with another tag",
			registrations: []registration{{message.Token{0x01}, "a", []byte("t1")}},
			continuation:  []byte("t2"),
			want:          -1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			request := func(token message.Token, setup func(r *pool.Message)) *pool.Message {
				r := cc.AcquireMessage(t.Context())
				t.Cleanup(func() { cc.ReleaseMessage(r) })
				r.SetCode(codes.FETCH)
				r.SetType(message.Confirmable)
				r.SetToken(token)
				require.NoError(t, r.SetPath("/records"))
				r.SetContentFormat(message.AppJSON)
				setup(r)
				return r
			}
			handled := 0
			handle := func(r *pool.Message) *pool.Message {
				resp := cc.AcquireMessage(t.Context())
				resp.SetToken(r.Token())
				w := responsewriter.New(resp, cc)
				t.Cleanup(func() { cc.ReleaseMessage(w.Message()) })
				bw.Handle(w, r, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
					handled++
					require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("small"))))
					w.Message().SetObserve(2)
				})
				return w.Message()
			}
			notifications := make([][]byte, 0, len(test.registrations))
			for _, reg := range test.registrations {
				resp := handle(request(reg.token, func(r *pool.Message) {
					r.SetObserve(0)
					if reg.tag != nil {
						require.NoError(t, r.SetRequestTag(reg.tag))
					}
					r.SetBody(bytes.NewReader([]byte(reg.query)))
				}))
				require.Equal(t, codes.Content, resp.Code())
			}
			for _, reg := range test.registrations {
				notification := bytes.Repeat([]byte(reg.query), 40)
				notifications = append(notifications, notification)
				msg := cc.AcquireMessage(t.Context())
				msg.SetCode(codes.Content)
				msg.SetToken(reg.token)
				msg.SetObserve(3)
				msg.SetBody(bytes.NewReader(notification))
				require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
					cc.ReleaseMessage(m)
					return nil
				}))
				cc.ReleaseMessage(msg)
			}
			handled = 0

			block2, err := EncodeBlockOption(SZX16, 1, false)
			require.NoError(t, err)
			resp := handle(request(message.Token{0x09}, func(r *pool.Message) {
				r.SetOptionUint32(message.Block2, block2)
				require.NoError(t, r.SetRequestTag(test.continuation))
			}))
			if test.want < 0 {
				// A continuation of no transfer has no request to continue
				// (RFC 7959 section 2.4).
				require.Zero(t, handled)
				require.Equal(t, codes.RequestEntityIncomplete, resp.Code())
				return
			}
			require.Zero(t, handled)
			require.Equal(t, codes.Content, resp.Code())
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, notifications[test.want][16:32], body)
		})
	}
}
