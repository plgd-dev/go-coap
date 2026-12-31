package observationidentity

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/stretchr/testify/require"
)

func TestRequestOptions(t *testing.T) {
	option := func(id message.OptionID, value string) message.Option {
		return message.Option{ID: id, Value: []byte(value)}
	}
	path, format, version := option(message.URIPath, "a"), option(message.ContentFormat, "\x32"), option(message.OCFContentFormatVersion, "\x08")
	block, otherBlock := option(message.QBlock1, "\x08"), option(message.QBlock1, "\x18")
	for _, test := range []struct {
		name string
		a, b message.Options
		// same, continued and upload are the results of NameSame, of
		// NameSameButPayload with b as the continuation, and of OfSameUpload.
		same, continued, upload bool
	}{
		{name: "none", same: true, continued: true},
		{name: "equal", a: message.Options{path, format}, b: message.Options{path, format}, same: true, continued: true},
		{name: "another value", a: message.Options{path}, b: message.Options{option(message.URIPath, "b")}},
		{name: "another option", a: message.Options{path}, b: message.Options{option(message.URIQuery, "a")}},
		{name: "divided otherwise", a: message.Options{path, path}, b: message.Options{option(message.URIPath, "aa")}},
		{name: "one more", a: message.Options{path}, b: message.Options{path, option(65000, "")}},
		{name: "Content-Format left out", a: message.Options{path, format}, b: message.Options{path}, continued: true},
		{name: "Content-Format added", a: message.Options{path}, b: message.Options{path, format}},
		{name: "version left out", a: message.Options{path, format, version}, b: message.Options{path, format}, continued: true},
		{name: "another version", a: message.Options{path, version}, b: message.Options{path, option(message.OCFContentFormatVersion, "\x10")}},
		{name: "next payload", a: message.Options{path, block}, b: message.Options{path, otherBlock}, same: true, continued: true, upload: true},
		{name: "payload of another body", a: message.Options{path, block}, b: message.Options{path, otherBlock, option(message.RequestTag, "1")}, same: true, continued: true},
		{name: "no payload", a: message.Options{path, block}, b: message.Options{path}, same: true, continued: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, b := NewRequestOptions(test.a), NewRequestOptions(test.b)
			require.Equal(t, test.same, a.NameSame(b))
			require.Equal(t, test.same, b.NameSame(a))
			require.Equal(t, test.continued, a.NameSameButPayload(b))
			require.Equal(t, test.upload, a.OfSameUpload(b))
		})
	}

	var none *RequestOptions
	require.True(t, none.NameSame(NewRequestOptions(nil)))
	require.False(t, none.HasObserve())
	require.False(t, NewRequestOptions(message.Options{path}).HasObserve())
	for _, options := range []*RequestOptions{none, NewRequestOptions(message.Options{path})} {
		_, err := options.Observe()
		require.ErrorIs(t, err, message.ErrOptionNotFound)
	}
	registration := NewRequestOptions(message.Options{option(message.Observe, "\x01"), path})
	require.True(t, registration.HasObserve())
	observe, err := registration.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
}
