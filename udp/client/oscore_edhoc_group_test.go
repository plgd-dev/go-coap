package client

import (
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// EDHOC without OSCORE gets a 4.00 for a unicast request, Confirmable or not,
// and no response for a request sent to a group.
func TestShouldRespondToEDHOCWithoutOSCORE(t *testing.T) {
	for _, test := range []struct {
		name string
		typ  message.Type
		dst  net.IP
		want bool
	}{
		{"unicast CON", message.Confirmable, net.IPv4(127, 0, 0, 1), true},
		{"unicast NON", message.NonConfirmable, net.IPv4(127, 0, 0, 1), true},
		{"no control message", message.NonConfirmable, nil, true},
		{"multicast NON", message.NonConfirmable, net.IPv4(224, 0, 1, 187), false},
		{"broadcast NON", message.NonConfirmable, net.IPv4(255, 255, 255, 255), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := pool.NewMessage(t.Context())
			req.SetCode(codes.POST)
			req.SetType(test.typ)
			req.ResetOptionsTo(message.Options{{ID: message.EDHOC}})
			if test.dst != nil {
				req.SetControlMessage(&coapNet.ControlMessage{Dst: test.dst})
			}
			for _, sendErrors := range []bool{false, true} {
				got := shouldRespondToOSCOREProcessingError(req, oscore.ErrEDHOCWithoutOSCORE, sendErrors, false)
				require.Equal(t, test.want, got, "OSCORE error responses %v", sendErrors)
			}
		})
	}
}
