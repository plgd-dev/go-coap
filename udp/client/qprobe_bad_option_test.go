package client

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

func TestQProbeBadOptionRelevantAcceptsBoundedDiagnostics(t *testing.T) {
	for _, test := range []struct {
		diagnostic string
		relevant   bool
	}{
		{diagnostic: "unknown critical option(s): 31", relevant: true},
		{diagnostic: "unknown critical option(s): 9,31,...", relevant: true},
		{diagnostic: "31", relevant: true},
		{diagnostic: "9,31", relevant: true},
		{diagnostic: "9,31,...", relevant: true},
		{diagnostic: "unknown critical option(s): 9", relevant: false},
		{diagnostic: "9,...", relevant: false},
		{diagnostic: "error 31", relevant: false},
		{diagnostic: "31,,9", relevant: false},
		{diagnostic: "", relevant: false},
	} {
		t.Run(test.diagnostic, func(t *testing.T) {
			response := pool.NewMessage(context.Background())
			response.SetCode(codes.BadOption)
			response.SetContentFormat(message.TextPlain)
			response.SetBody(bytes.NewReader([]byte(test.diagnostic)))
			require.Equal(t, test.relevant, qProbeBadOptionRelevant(response))
		})
	}
}
