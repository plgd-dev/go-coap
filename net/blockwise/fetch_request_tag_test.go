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
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// The continuations of FETCH notifications, sent with a new token and without
// a payload (RFC 7959 section 2.6), select the notification of the
// observation whose registration carried their Request-Tag (RFC 9175 section
// 3.3), also when other FETCH observations of the resource match them. The
// list of Request-Tag options is compared whole, and a continuation with a
// Request-Tag never continues an observation registered with another list or
// without one, which is another request: it gets 4.08 and leaves the
// transfers as they were. A continuation without a Request-Tag continues an
// observation registered without one first; it continues one registered with
// a Request-Tag, as a client that added it only to the blocks of its query
// does, only when no other observation of the resource matches it.
func TestFetchNotificationContinuationSelectsItsObservationByRequestTag(t *testing.T) {
	type registration struct {
		token message.Token
		query string
		tags  [][]byte
	}
	tags := func(values ...string) [][]byte {
		r := make([][]byte, 0, len(values))
		for _, v := range values {
			r = append(r, []byte(v))
		}
		return r
	}
	for _, test := range []struct {
		name          string
		registrations []registration
		continuation  [][]byte
		want          int
	}{
		{
			name:          "first of two tagged observations",
			registrations: []registration{{message.Token{0x01}, "a", tags("t1")}, {message.Token{0x02}, "b", tags("t2")}},
			continuation:  tags("t1"),
			want:          0,
		},
		{
			name:          "second of two tagged observations",
			registrations: []registration{{message.Token{0x01}, "a", tags("t1")}, {message.Token{0x02}, "b", tags("t2")}},
			continuation:  tags("t2"),
			want:          1,
		},
		{
			name:          "tagged observation beside an untagged one",
			registrations: []registration{{message.Token{0x01}, "a", nil}, {message.Token{0x02}, "b", tags("t2")}},
			continuation:  tags("t2"),
			want:          1,
		},
		{
			name:          "untagged observation",
			registrations: []registration{{message.Token{0x01}, "a", nil}},
			continuation:  tags("t1"),
			want:          -1,
		},
		{
			name:          "observation with another tag",
			registrations: []registration{{message.Token{0x01}, "a", tags("t1")}},
			continuation:  tags("t2"),
			want:          -1,
		},
		{
			name:          "unknown tag beside an untagged and a tagged observation",
			registrations: []registration{{message.Token{0x01}, "a", nil}, {message.Token{0x02}, "b", tags("t2")}},
			continuation:  tags("t3"),
			want:          -1,
		},
		{
			name:          "untagged continuation beside a tagged observation",
			registrations: []registration{{message.Token{0x01}, "a", tags("t1")}, {message.Token{0x02}, "b", nil}},
			want:          1,
		},
		{
			name:          "untagged continuation of the only tagged observation",
			registrations: []registration{{message.Token{0x01}, "a", tags("t1")}},
			want:          0,
		},
		{
			name:          "untagged continuation of two tagged observations",
			registrations: []registration{{message.Token{0x01}, "a", tags("t1")}, {message.Token{0x02}, "b", tags("t2")}},
			want:          -1,
		},
		{
			name:          "first of two tag lists with the same first value",
			registrations: []registration{{message.Token{0x01}, "a", tags("t", "1")}, {message.Token{0x02}, "b", tags("t", "2")}},
			continuation:  tags("t", "1"),
			want:          0,
		},
		{
			name:          "second of two tag lists with the same first value",
			registrations: []registration{{message.Token{0x01}, "a", tags("t", "1")}, {message.Token{0x02}, "b", tags("t", "2")}},
			continuation:  tags("t", "2"),
			want:          1,
		},
		{
			name:          "tag list that differs in its second value",
			registrations: []registration{{message.Token{0x01}, "a", tags("t", "1")}},
			continuation:  tags("t", "3"),
			want:          -1,
		},
		{
			name:          "first value of a tag list",
			registrations: []registration{{message.Token{0x01}, "a", tags("t", "1")}},
			continuation:  tags("t"),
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
					for _, tag := range reg.tags {
						r.AddOptionBytes(message.RequestTag, tag)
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
			transfers := func() map[blockwiseKey]*sendingMessage {
				r := make(map[blockwiseKey]*sendingMessage)
				bw.sendingMessagesCache.Range(func(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
					if !element.Data().superseded.Load() {
						r[key] = element.Data()
					}
					return true
				})
				return r
			}
			before := transfers()
			require.Len(t, before, len(test.registrations), "each notification is stored")

			block2, err := EncodeBlockOption(SZX16, 1, false)
			require.NoError(t, err)
			resp := handle(request(message.Token{0x09}, func(r *pool.Message) {
				r.SetOptionUint32(message.Block2, block2)
				for _, tag := range test.continuation {
					r.AddOptionBytes(message.RequestTag, tag)
				}
			}))
			if test.want < 0 {
				// A continuation of no transfer has no request to continue
				// (RFC 7959 section 2.4).
				require.Zero(t, handled)
				require.Equal(t, codes.RequestEntityIncomplete, resp.Code())
				require.Equal(t, before, transfers(), "the transfers of the observations stay as they were")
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

// A FETCH Observe registration whose query was sent in blocks keeps the
// Request-Tag of that upload, so a continuation of its notification that
// repeats the Request-Tag still finds the notification.
func TestFetchNotificationOfARegistrationSentInBlocksIsContinuedWithItsRequestTag(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	query := bytes.Repeat([]byte{'q'}, 24)
	notification := bytes.Repeat([]byte{'N'}, 40)
	request := func(token message.Token, setup func(r *pool.Message)) *pool.Message {
		r := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(r) })
		r.SetCode(codes.FETCH)
		r.SetType(message.Confirmable)
		r.SetToken(token)
		require.NoError(t, r.SetPath("/fetch"))
		r.SetContentFormat(message.AppJSON)
		setup(r)
		return r
	}
	handle := func(r *pool.Message) *pool.Message {
		resp := cc.AcquireMessage(t.Context())
		resp.SetToken(r.Token())
		w := responsewriter.New(resp, cc)
		t.Cleanup(func() { cc.ReleaseMessage(w.Message()) })
		bw.Handle(w, r, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("small"))))
			w.Message().SetObserve(2)
		})
		return w.Message()
	}
	for num, payload := range [][]byte{query[:16], query[16:]} {
		block, err := EncodeBlockOption(SZX16, int64(num), num == 0)
		require.NoError(t, err)
		resp := handle(request(token, func(r *pool.Message) {
			r.SetObserve(0)
			require.NoError(t, r.SetRequestTag([]byte("tag")))
			r.SetOptionUint32(message.Block1, block)
			r.SetBody(bytes.NewReader(payload))
		}))
		if num == 0 {
			require.Equal(t, codes.Continue, resp.Code())
		} else {
			require.Equal(t, codes.Content, resp.Code())
		}
	}

	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(3)
	msg.SetBody(bytes.NewReader(notification))
	require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
		cc.ReleaseMessage(m)
		return nil
	}))

	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	resp := handle(request(message.Token{0x02}, func(r *pool.Message) {
		r.SetOptionUint32(message.Block2, block2)
		require.NoError(t, r.SetRequestTag([]byte("tag")))
	}))
	require.Equal(t, codes.Content, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, notification[16:32], body)
	_, err = resp.Options().Observe()
	require.Error(t, err, "a continuation response is not a notification")
}

// A continuation with the token of a FETCH notification finds its transfer
// directly, under that token, and still continues it only with the whole
// Request-Tag list of its registration (RFC 9175 section 3.3); without a
// Request-Tag, as a client that added it only to the blocks of its query
// sends it, it continues it too.
func TestFetchNotificationContinuationWithItsTokenChecksTheRequestTag(t *testing.T) {
	for _, test := range []struct {
		name         string
		continuation [][]byte
		served       bool
	}{
		{name: "same tag list", continuation: [][]byte{[]byte("a"), []byte("b")}, served: true},
		{name: "tag list that differs in its second value", continuation: [][]byte{[]byte("a"), []byte("c")}},
		{name: "first value of the tag list", continuation: [][]byte{[]byte("a")}},
		{name: "no tag", served: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			token := message.Token{0x01}
			notification := bytes.Repeat([]byte{'N'}, 40)
			request := func(setup func(r *pool.Message)) *pool.Message {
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
			resp := handle(request(func(r *pool.Message) {
				r.SetObserve(0)
				r.AddOptionBytes(message.RequestTag, []byte("a"))
				r.AddOptionBytes(message.RequestTag, []byte("b"))
				r.SetBody(bytes.NewReader([]byte("q")))
			}))
			require.Equal(t, codes.Content, resp.Code())
			msg := cc.AcquireMessage(t.Context())
			msg.SetCode(codes.Content)
			msg.SetToken(token)
			msg.SetObserve(3)
			msg.SetBody(bytes.NewReader(notification))
			require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
				cc.ReleaseMessage(m)
				return nil
			}))
			cc.ReleaseMessage(msg)
			handled = 0
			transfers := func() map[blockwiseKey]*sendingMessage {
				r := make(map[blockwiseKey]*sendingMessage)
				bw.sendingMessagesCache.Range(func(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
					if !element.Data().superseded.Load() {
						r[key] = element.Data()
					}
					return true
				})
				return r
			}
			before := transfers()
			require.Len(t, before, 1, "the notification is stored")

			block2, err := EncodeBlockOption(SZX16, 1, false)
			require.NoError(t, err)
			continuation := request(func(r *pool.Message) {
				r.SetOptionUint32(message.Block2, block2)
				for _, tag := range test.continuation {
					r.AddOptionBytes(message.RequestTag, tag)
				}
			})
			resp = handle(continuation)
			require.Zero(t, handled)
			if !test.served {
				require.Equal(t, codes.RequestEntityIncomplete, resp.Code())
				require.Equal(t, before, transfers(), "the transfer stays")
				return
			}
			require.Equal(t, codes.Content, resp.Code())
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, notification[16:32], body)
		})
	}
}
