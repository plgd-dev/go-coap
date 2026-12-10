package message

import (
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// MaxTokenSize maximum of token size that can be used in message
const MaxTokenSize = 8

type Message struct {
	Token   Token
	Options Options
	Code    codes.Code
	Payload []byte

	// For DTLS and UDP messages
	MessageID int32 // uint16 is valid, all other values are invalid, -1 is used for unset
	Type      Type  // uint8 is valid, all other values are invalid, -1 is used for unset
}

func (r *Message) String() string {
	if r == nil {
		return "nil"
	}
	buf := fmt.Sprintf("Code: %v, Token: %v", r.Code, r.Token)
	path, err := r.Options.Path()
	switch {
	case err == nil:
		buf = fmt.Sprintf("%s, Path: %q", buf, path)
	case !errors.Is(err, ErrOptionNotFound):
		// A path that is not valid UTF-8 or has a segment with "/" is logged
		// by its segments, so its presence is not hidden.
		buf = fmt.Sprintf("%s, PathSegments(invalid): %q", buf, r.Options.uriPathSegments())
	}
	cf, err := r.Options.ContentFormat()
	if err == nil {
		buf = fmt.Sprintf("%s, ContentFormat: %v", buf, cf)
	}
	queries, err := r.Options.Queries()
	if err == nil {
		buf = fmt.Sprintf("%s, Queries: %q", buf, queries)
	}
	if ValidateType(r.Type) {
		buf = fmt.Sprintf("%s, Type: %v", buf, r.Type)
	}
	if ValidateMID(r.MessageID) {
		buf = fmt.Sprintf("%s, MessageID: %v", buf, r.MessageID)
	}
	if len(r.Payload) > 0 {
		buf = fmt.Sprintf("%s, PayloadLen: %v", buf, len(r.Payload))
	}
	return buf
}

func (options Options) uriPathSegments() []string {
	var segments []string
	for _, o := range options {
		if o.ID == URIPath {
			segments = append(segments, string(o.Value))
		}
	}
	return segments
}

// IsPing returns true if the message is a ping.
func (r *Message) IsPing(isTCP bool) bool {
	if isTCP {
		return r.Code == codes.Ping
	}
	return r.Code == codes.Empty && r.Type == Confirmable && len(r.Token) == 0 && len(r.Options) == 0 && len(r.Payload) == 0
}
