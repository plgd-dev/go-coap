package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

const (
	testOriginHost = "origin.example"
	testPublicIPv4 = "8.8.8.8"
	testProxyID    = "proxy-a"
)

type testOrigin struct {
	context         *oscore.Context
	expectedPayload []byte
	called          bool
}

func (o *testOrigin) RoundTrip(_ context.Context, target oscore.ProxyTarget, request message.Message) (message.Message, error) {
	o.called = true
	if target.Host != testOriginHost || target.Port != "5683" || target.Scheme != "coap" {
		return message.Message{}, errors.New("unexpected target")
	}
	if !bytes.Equal(request.Payload, o.expectedPayload) {
		return message.Message{}, errors.New("forwarder changed OSCORE ciphertext")
	}
	if request.Options.HasOption(message.ProxyURI) {
		return message.Message{}, errors.New("forwarder left Proxy-Uri on the origin request")
	}
	if host, err := request.Options.GetString(message.URIHost); err != nil || host != testOriginHost {
		return message.Message{}, errors.New("forwarder did not set origin Uri-Host")
	}
	opened, exchange, err := o.context.UnprotectRequest(request)
	if err != nil {
		return message.Message{}, err
	}
	path, err := opened.Options.Path()
	if err != nil {
		return message.Message{}, fmt.Errorf("read origin Uri-Path: %w", err)
	}
	if path != "/sensors/temp" {
		return message.Message{}, fmt.Errorf("origin received incorrect protected Uri-Path %q", path)
	}
	queries, err := opened.Options.Queries()
	if err != nil || len(queries) != 1 || queries[0] != "unit=celsius" {
		return message.Message{}, errors.New("origin received incorrect protected Uri-Query")
	}
	return o.context.ProtectResponse(message.Message{
		Code:    codes.Content,
		Payload: []byte("temperature"),
	}, exchange)
}

func TestForwarderRelaysOSCOREWithoutDecrypting(t *testing.T) {
	secret := []byte("0123456789abcdef")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	originContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte{1},
		RecipientID:                  []byte{0},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, exchange, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET,
		Options: message.Options{{
			ID:    message.ProxyURI,
			Value: []byte("coap://" + testOriginHost + ":5683/sensors/temp?unit=celsius"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	origin := &testOrigin{context: originContext, expectedPayload: append([]byte(nil), request.Payload...)}
	forwarder := Forwarder{
		RoundTripper: origin,
		AllowTarget: func(_ context.Context, target oscore.ProxyTarget) bool {
			return target.Host == testOriginHost
		},
	}

	response, err := forwarder.Forward(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if !origin.called {
		t.Fatal("origin was not called")
	}
	opened, err := clientContext.UnprotectResponse(response, exchange)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Code != codes.Content || string(opened.Payload) != "temperature" {
		t.Fatalf("opened response = %+v", opened)
	}
}

func TestForwarderLeavesMessageIDUnset(t *testing.T) {
	called := false
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(
			_ context.Context, _ oscore.ProxyTarget, request message.Message,
		) (message.Message, error) {
			called = true
			if message.ValidateMID(request.MessageID) {
				t.Errorf("forwarded request has Message ID %d, want it unset", request.MessageID)
			}
			return message.Message{Code: codes.Changed, Token: request.Token}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}
	request := validProtectedProxyRequest(t)
	request.MessageID = 0x1234
	if _, err := forwarder.Forward(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("round tripper was not called")
	}
}

func TestForwarderRequiresTargetAllowlist(t *testing.T) {
	forwarder := Forwarder{RoundTripper: RoundTripperFunc(func(
		context.Context, oscore.ProxyTarget, message.Message,
	) (message.Message, error) {
		return message.Message{}, nil
	})}
	_, err := forwarder.Forward(context.Background(), validProtectedProxyRequest(t))
	if !errors.Is(err, ErrInvalidForwarderConfig) {
		t.Fatalf("Forward error = %v", err)
	}
}

func TestForwarderRejectsInvalidDiagnosticConfiguration(t *testing.T) {
	for _, test := range []struct {
		name    string
		proxyID string
		maxSize int
	}{
		{name: "proxy identifier contains space", proxyID: "proxy id"},
		{name: "proxy identifier is not UTF-8", proxyID: string([]byte{0xff})},
		{name: "negative payload size", proxyID: testProxyID, maxSize: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			forwarder := Forwarder{
				ProxyID:                  test.proxyID,
				MaxDiagnosticPayloadSize: test.maxSize,
				RoundTripper: RoundTripperFunc(func(
					context.Context, oscore.ProxyTarget, message.Message,
				) (message.Message, error) {
					t.Fatal("round trip called with invalid configuration")
					return message.Message{}, nil
				}),
				AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
			}
			_, err := forwarder.Forward(context.Background(), validProtectedProxyRequest(t))
			if !errors.Is(err, ErrInvalidForwarderConfig) {
				t.Fatalf("Forward error = %v, want ErrInvalidForwarderConfig", err)
			}
		})
	}
}

func TestForwarderRejectsDisallowedTargetBeforeDial(t *testing.T) {
	err := forwardToDisallowedTarget(t, "coap://blocked.example/resource")
	if !errors.Is(err, ErrTargetNotAllowed) {
		t.Fatalf("Forward error = %v", err)
	}
}

func TestForwarderErrorEscapesTheTargetHost(t *testing.T) {
	// url.Parse accepts percent-encoded bytes above 0x7f in the host, such as
	// a line separator; errors quote it, as they are reported to OnError.
	err := forwardToDisallowedTarget(t, "coap://a%E2%80%A8b")
	if !errors.Is(err, ErrTargetNotAllowed) {
		t.Fatalf("Forward error = %v", err)
	}
	if !strings.Contains(err.Error(), `\u2028`) || strings.ContainsRune(err.Error(), '\u2028') {
		t.Fatalf("Forward error = %q, want the host escaped", err.Error())
	}
}

// forwardToDisallowedTarget forwards an OSCORE request to proxyURI, which the
// forwarder does not allow, and checks that the origin is not dialed.
func forwardToDisallowedTarget(t *testing.T, proxyURI string) error {
	t.Helper()
	secret := []byte("0123456789abcdef")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET,
		Options: message.Options{{
			ID:    message.ProxyURI,
			Value: []byte(proxyURI),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	origin := &testOrigin{}
	forwarder := Forwarder{
		RoundTripper: origin,
		AllowTarget:  func(context.Context, oscore.ProxyTarget) bool { return false },
	}
	_, err = forwarder.Forward(context.Background(), request)
	if origin.called {
		t.Fatal("round trip attempted for a denied target")
	}
	return err
}

func TestForwarderRejectsProxyURIPathResolvedAway(t *testing.T) {
	for _, proxyURI := range []string{"coap://origin.example/a/..", "coap://origin.example/.", "coap://origin.example/%2E%2E"} {
		t.Run(proxyURI, func(t *testing.T) {
			clientContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("0123456789abcdef"),
				SenderID:                     []byte{0},
				RecipientID:                  []byte{1},
			})
			if err != nil {
				t.Fatal(err)
			}
			request, _, err := clientContext.ProtectRequest(message.Message{
				Code:    codes.GET,
				Options: message.Options{{ID: message.ProxyURI, Value: []byte("coap://origin.example")}},
			})
			if err != nil {
				t.Fatal(err)
			}
			// A correct client sends only the authority; put the path back outside.
			request.Options, _, err = request.Options.SetString(make([]byte, len(proxyURI)), message.ProxyURI, proxyURI)
			if err != nil {
				t.Fatal(err)
			}
			origin := &testOrigin{}
			forwarder := Forwarder{
				RoundTripper: origin,
				AllowTarget:  func(context.Context, oscore.ProxyTarget) bool { return true },
			}
			_, err = forwarder.Forward(context.Background(), request)
			if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "only an authority") {
				t.Fatalf("Forward error = %v", err)
			}
			if origin.called {
				t.Fatal("round trip attempted for a Proxy-Uri with a path")
			}
		})
	}
}

func TestParseAuthorityProxyURI(t *testing.T) {
	for _, proxyURI := range []string{"coap://origin.example", "coap://origin.example/"} {
		if _, err := parseAuthorityProxyURI(proxyURI); err != nil {
			t.Fatalf("parseAuthorityProxyURI(%q) = %v", proxyURI, err)
		}
	}
	for _, proxyURI := range []string{"coap://origin.example/a", "coap://origin.example/a/..", "coap://origin.example/%2E", "coap://origin.example?q", "coap://origin.example?", "coap://origin.example/?"} {
		if _, err := parseAuthorityProxyURI(proxyURI); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("parseAuthorityProxyURI(%q) = %v", proxyURI, err)
		}
	}
}

func TestForwarderMapsInvalidOriginResponseToBadGateway(t *testing.T) {
	tests := []struct {
		name     string
		response message.Message
	}{
		{name: "invalid code", response: message.Message{Code: codes.Empty}},
		{name: "invalid token", response: message.Message{Code: codes.Content, Token: []byte{2}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			forwarder := Forwarder{
				RoundTripper: RoundTripperFunc(func(context.Context, oscore.ProxyTarget, message.Message) (message.Message, error) {
					return test.response, nil
				}),
				AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
			}
			_, err := forwarder.Forward(context.Background(), validProtectedProxyRequest(t))
			if !errors.Is(err, ErrBadGateway) {
				t.Fatalf("Forward error = %v, want ErrBadGateway", err)
			}
			if got := errorCode(err); got != codes.BadGateway {
				t.Fatalf("errorCode = %v, want 5.02", got)
			}
		})
	}
}

func TestAllowPublicIPLiteralTarget(t *testing.T) {
	for _, test := range []struct {
		host string
		port string
		want bool
	}{
		{host: testPublicIPv4, port: "5683", want: true},
		{host: testPublicIPv4, port: "5684", want: true},
		{host: "2001:4860:4860::8888", port: "5683", want: true},
		{host: "2001:200::1", want: true},
		{host: "2a00:1450::1", want: true},
		{host: "::ffff:" + testPublicIPv4, port: "5683", want: true},
		{host: testPublicIPv4, port: "8080"},
		{host: "127.0.0.1"},
		{host: "10.0.0.1"},
		{host: "169.254.1.1"},
		{host: "::1"},
		{host: "fe80::1"},
		{host: "100.64.0.1"},
		{host: "64:ff9b::a00:1%eth0"},
		{host: "fec0::1"},
		{host: "100::1"},
		{host: "100:0:0:1::1"},
		{host: "200::1"},
		{host: "400::1"},
		{host: "1fff:ffff::1"},
		{host: "4000::1"},
		{host: "fe00::1"},
		{host: "::ffff:0:10.0.0.1"},
		{host: "5f00::1"},
		{host: "5f00:1234::1"},
		{host: "::1.2.3.4"},
		{host: "0.1.2.3"},
		{host: "192.0.0.1"},
		{host: "192.0.2.1"},
		{host: "192.88.99.1"},
		{host: "198.18.0.1"},
		{host: "198.51.100.1"},
		{host: "203.0.113.1"},
		{host: "240.0.0.1"},
		{host: "255.255.255.255"},
		{host: "64:ff9b::808:808"},
		{host: "64:ff9b:1::a00:1"},
		{host: "2001::1"},
		{host: "2001:2::1"},
		{host: "2001:10::1"},
		{host: "2001:1ff::1"},
		{host: "2001:db8::1"},
		{host: "2002::1"},
		{host: "3ffe::1"},
		{host: "3fff::1"},
		{host: "::ffff:192.0.2.1"},
		{host: "::ffff:100.64.0.1"},
		{host: "origin.example"},
	} {
		t.Run(test.host, func(t *testing.T) {
			port := test.port
			if port == "" {
				port = "5683"
			}
			if got := AllowPublicIPLiteralTarget(context.Background(), oscore.ProxyTarget{
				Host: test.host, Port: port,
			}); got != test.want {
				t.Fatalf("AllowPublicIPLiteralTarget(%q:%q) = %t, want %t",
					test.host, port, got, test.want)
			}
		})
	}
}

func TestAllowPublicIPLiteralTargetConfigurablePorts(t *testing.T) {
	target := oscore.ProxyTarget{Host: testPublicIPv4, Port: "8443"}
	if !AllowPublicIPLiteralTargetWithPorts(context.Background(), target, 8443) {
		t.Fatal("configured public target port was rejected")
	}
	if AllowPublicIPLiteralTargetWithPorts(context.Background(), target, 5683, 5684) {
		t.Fatal("unconfigured public target port was allowed")
	}
}

func TestForwarderRateLimitRejectsBeforeRoundTrip(t *testing.T) {
	originCalled := false
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	var rateLimitedPeer net.Addr
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(context.Context, oscore.ProxyTarget, message.Message) (message.Message, error) {
			originCalled = true
			return message.Message{}, nil
		}),
		AllowTarget: func(_ context.Context, target oscore.ProxyTarget) bool {
			return target.Host == testOriginHost
		},
		RateLimit: func(_ context.Context, gotPeer net.Addr, target oscore.ProxyTarget) bool {
			rateLimitedPeer = gotPeer
			return target.Host != testOriginHost
		},
	}
	_, err := forwarder.ForwardFrom(context.Background(), peer, validProtectedProxyRequest(t))
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("Forward error = %v, want ErrRateLimited", err)
	}
	if got := errorCode(err); got != codes.TooManyRequests {
		t.Fatalf("errorCode = %v, want TooManyRequests", got)
	}
	if originCalled {
		t.Fatal("round trip attempted for a rate-limited request")
	}
	if rateLimitedPeer == nil || rateLimitedPeer.String() != peer.String() {
		t.Fatalf("rate limiter peer = %v, want %v", rateLimitedPeer, peer)
	}
}

func TestForwarderReportUsesOnErrorCallback(t *testing.T) {
	want := errors.New("forwarding failed")
	var got error
	(&Forwarder{OnError: func(err error) {
		got = err
	}}).report(want)
	if !errors.Is(got, want) {
		t.Fatalf("OnError received %v, want %v", got, want)
	}

	// Without a callback, reporting is intentionally a no-op.
	(&Forwarder{}).report(want)
}

func validProtectedProxyRequest(t *testing.T) message.Message {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("0123456789abcdef"),
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET,
		Options: message.Options{{
			ID:    message.ProxyURI,
			Value: []byte("coap://" + testOriginHost + "/sensors/temp"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestForwarderDecrementsHopLimit(t *testing.T) {
	for _, test := range []struct {
		name            string
		received        []byte
		initialHopLimit uint8
		want            uint32
	}{
		{name: "two", received: []byte{2}, want: 1},
		{name: "received", received: []byte{4}, want: 3},
		{name: "maximum", received: []byte{255}, want: 254},
		{name: "absent", want: defaultInitialHopLimit - 1},
		{name: "absent with configured initial", initialHopLimit: 3, want: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var forwarded message.Message
			forwarder := Forwarder{
				RoundTripper: RoundTripperFunc(func(
					_ context.Context, _ oscore.ProxyTarget, request message.Message,
				) (message.Message, error) {
					forwarded = request
					return message.Message{Code: codes.Content, Token: request.Token}, nil
				}),
				AllowTarget:     func(context.Context, oscore.ProxyTarget) bool { return true },
				InitialHopLimit: test.initialHopLimit,
			}
			request := validProtectedProxyRequest(t)
			if test.received != nil {
				request.Options = append(request.Options, message.Option{
					ID: message.HopLimit, Value: test.received,
				})
				sortOptions(request.Options)
			}
			if _, err := forwarder.Forward(context.Background(), request); err != nil {
				t.Fatal(err)
			}
			got, err := forwarded.Options.GetUint32(message.HopLimit)
			if err != nil {
				t.Fatalf("forwarded request has no Hop-Limit: %v", err)
			}
			if got != test.want {
				t.Fatalf("forwarded Hop-Limit = %d, want %d", got, test.want)
			}
			for i := 1; i < len(forwarded.Options); i++ {
				if forwarded.Options[i].ID < forwarded.Options[i-1].ID {
					t.Fatalf("forwarded options are not sorted: %v", forwarded.Options)
				}
			}
		})
	}
}

func TestForwarderIgnoresDuplicateHopLimitAsUnknownElectiveOption(t *testing.T) {
	request := validProtectedProxyRequest(t)
	request.Options = append(request.Options,
		message.Option{ID: message.HopLimit, Value: []byte{4}},
		message.Option{ID: message.HopLimit, Value: []byte{9}},
	)
	sortOptions(request.Options)

	var forwarded message.Message
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(
			_ context.Context, _ oscore.ProxyTarget, request message.Message,
		) (message.Message, error) {
			forwarded = request
			return message.Message{Code: codes.Content, Token: request.Token}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}
	if _, err := forwarder.Forward(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	var hopLimits []byte
	for _, option := range forwarded.Options {
		if option.ID == message.HopLimit {
			hopLimits = append(hopLimits, option.Value[0])
		}
	}
	if len(hopLimits) != 1 || hopLimits[0] != 3 {
		t.Fatalf("forwarded Hop-Limit values = %v, want [3]", hopLimits)
	}
}

func TestForwarderRejectsExhaustedAndInvalidHopLimit(t *testing.T) {
	for _, test := range []struct {
		name     string
		value    []byte
		wantErr  error
		wantCode codes.Code
	}{
		{name: "exhausted", value: []byte{1}, wantErr: ErrHopLimitReached, wantCode: codes.HopLimitReached},
		{name: "zero", value: []byte{0}, wantErr: ErrInvalidRequest, wantCode: codes.BadRequest},
		{name: "empty", value: []byte{}, wantErr: ErrInvalidRequest, wantCode: codes.BadRequest},
		{name: "leading zero encoding", value: []byte{0, 1}, wantErr: ErrInvalidRequest, wantCode: codes.BadRequest},
		{name: "too long", value: []byte{1, 1}, wantErr: ErrInvalidRequest, wantCode: codes.BadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			originCalled := false
			forwarder := Forwarder{
				RoundTripper: RoundTripperFunc(func(
					context.Context, oscore.ProxyTarget, message.Message,
				) (message.Message, error) {
					originCalled = true
					return message.Message{}, nil
				}),
				AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
			}
			request := validProtectedProxyRequest(t)
			request.Options = append(request.Options, message.Option{
				ID: message.HopLimit, Value: test.value,
			})
			sortOptions(request.Options)
			_, err := forwarder.Forward(context.Background(), request)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Forward error = %v, want %v", err, test.wantErr)
			}
			if got := errorCode(err); got != test.wantCode {
				t.Fatalf("errorCode = %v, want %v", got, test.wantCode)
			}
			if originCalled {
				t.Fatal("request was forwarded although it cannot take another hop")
			}
		})
	}
}

func TestForwarderRejectsMalformedWireHopLimit(t *testing.T) {
	request := validProtectedProxyRequest(t)
	request.Options = append(request.Options, message.Option{
		ID: message.HopLimit, Value: []byte{1, 1},
	})
	sortOptions(request.Options)
	encoded := make([]byte, 256)
	n, err := request.Options.Marshal(encoded)
	if err != nil {
		t.Fatal(err)
	}
	decoded := make(message.Options, 0, len(request.Options))
	if _, decodeErr := decoded.Unmarshal(encoded[:n], message.CoapOptionDefs); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	request.Options = decoded

	originCalled := false
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(
			context.Context, oscore.ProxyTarget, message.Message,
		) (message.Message, error) {
			originCalled = true
			return message.Message{}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}
	_, err = forwarder.Forward(context.Background(), request)
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Forward error = %v, want ErrInvalidRequest", err)
	}
	if got := errorCode(err); got != codes.BadRequest {
		t.Fatalf("errorCode = %v, want 4.00", got)
	}
	if originCalled {
		t.Fatal("request with malformed wire Hop-Limit was forwarded")
	}
}

func TestForwarderRejectsInitialHopLimitOfOne(t *testing.T) {
	originCalled := false
	forwarder := Forwarder{
		InitialHopLimit: 1,
		RoundTripper: RoundTripperFunc(func(
			context.Context, oscore.ProxyTarget, message.Message,
		) (message.Message, error) {
			originCalled = true
			return message.Message{}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}

	_, err := forwarder.Forward(context.Background(), validProtectedProxyRequest(t))
	if !errors.Is(err, ErrHopLimitReached) {
		t.Fatalf("Forward error = %v, want ErrHopLimitReached", err)
	}
	if originCalled {
		t.Fatal("request was forwarded with an exhausted initial Hop-Limit")
	}
}

func TestForwarderRejectsExhaustedHopLimitBeforeRateLimit(t *testing.T) {
	request := validProtectedProxyRequest(t)
	request.Options = append(request.Options, message.Option{
		ID: message.HopLimit, Value: []byte{1},
	})
	sortOptions(request.Options)
	rateLimitCalled := false
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(
			context.Context, oscore.ProxyTarget, message.Message,
		) (message.Message, error) {
			t.Fatal("round trip called for exhausted Hop-Limit")
			return message.Message{}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
		RateLimit: func(context.Context, net.Addr, oscore.ProxyTarget) bool {
			rateLimitCalled = true
			return true
		},
	}

	_, err := forwarder.Forward(context.Background(), request)
	if !errors.Is(err, ErrHopLimitReached) {
		t.Fatalf("Forward error = %v, want ErrHopLimitReached", err)
	}
	if rateLimitCalled {
		t.Fatal("rate limiter called for an exhausted Hop-Limit")
	}
}

func TestForwarderStopsForwardingLoop(t *testing.T) {
	const loopGuard = 200
	var (
		forwarder Forwarder
		hops      int
	)
	loopGuardReached := errors.New("loop guard reached")
	forwarder = Forwarder{
		RoundTripper: RoundTripperFunc(func(
			ctx context.Context, _ oscore.ProxyTarget, request message.Message,
		) (message.Message, error) {
			hops++
			if hops > loopGuard {
				return message.Message{}, loopGuardReached
			}
			// The next proxy in the loop is routed back to this one.
			return forwarder.Forward(ctx, relayedProxyRequest(request))
		}),
		AllowTarget: func(_ context.Context, target oscore.ProxyTarget) bool {
			return target.Host == testOriginHost
		},
	}
	_, err := forwarder.Forward(context.Background(), validProtectedProxyRequest(t))
	if errors.Is(err, loopGuardReached) {
		t.Fatalf("request was forwarded %d times without reaching a hop limit", hops)
	}
	if !errors.Is(err, ErrHopLimitReached) {
		t.Fatalf("Forward error = %v, want ErrHopLimitReached", err)
	}
	if hops != defaultInitialHopLimit-1 {
		t.Fatalf("forwarded hops = %d, want %d", hops, defaultInitialHopLimit-1)
	}
	if got := errorCode(err); got != codes.HopLimitReached {
		t.Fatalf("errorCode = %v, want 5.08", got)
	}
}

func TestForwarderAddsProxyIDToReceivedHopLimitResponse(t *testing.T) {
	request := validProtectedProxyRequest(t)
	forwarder := Forwarder{
		ProxyID:                  testProxyID,
		MaxDiagnosticPayloadSize: 64,
		RoundTripper: RoundTripperFunc(func(
			_ context.Context, _ oscore.ProxyTarget, request message.Message,
		) (message.Message, error) {
			return message.Message{
				Code:    codes.HopLimitReached,
				Token:   request.Token,
				Payload: []byte("proxy-origin"),
				Options: message.Options{{
					ID:    message.ContentFormat,
					Value: []byte{byte(message.TextPlain)},
				}},
			}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}

	response, err := forwarder.Forward(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(response.Payload), "proxy-a proxy-origin"; got != want {
		t.Fatalf("diagnostic payload = %q, want %q", got, want)
	}
	if response.Options.HasOption(message.ContentFormat) {
		t.Fatal("5.08 response has a Content-Format option")
	}
}

func TestForwarderPropagatesHopLimitDiagnosticIdentifiers(t *testing.T) {
	response := message.Message{Code: codes.HopLimitReached, Payload: []byte("origin")}
	for _, proxyID := range []string{testProxyID, "proxy-b"} {
		forwarder := Forwarder{MaxDiagnosticPayloadSize: 64}
		var err error
		response, err = forwarder.prepareHopLimitResponse(response, proxyID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if got, want := string(response.Payload), "proxy-b proxy-a origin"; got != want {
		t.Fatalf("diagnostic payload = %q, want %q", got, want)
	}
}

func TestForwarderDoesNotForwardHopLimitResponseContainingOwnID(t *testing.T) {
	request := validProtectedProxyRequest(t)
	forwarder := Forwarder{
		ProxyID: testProxyID,
		RoundTripper: RoundTripperFunc(func(
			_ context.Context, _ oscore.ProxyTarget, request message.Message,
		) (message.Message, error) {
			return message.Message{
				Code:    codes.HopLimitReached,
				Token:   request.Token,
				Payload: []byte("proxy-b proxy-a proxy-origin"),
			}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}

	_, err := forwarder.Forward(context.Background(), request)
	if !errors.Is(err, ErrHopLimitLoop) {
		t.Fatalf("Forward error = %v, want ErrHopLimitLoop", err)
	}
	if got := errorCode(err); got != codes.HopLimitReached {
		t.Fatalf("errorCode = %v, want 5.08", got)
	}
}

func TestForwarderLoopCheckOfLargePayload(t *testing.T) {
	separators := strings.Repeat(" ", 1<<20)
	for _, test := range []struct {
		name    string
		payload string
		want    error
	}{
		{name: "separators only", payload: separators},
		{name: "own ID first", payload: testProxyID + separators, want: ErrHopLimitLoop},
		{name: "own ID last", payload: separators + testProxyID, want: ErrHopLimitLoop},
		{name: "own ID within another ID", payload: separators + "x" + testProxyID + " " + testProxyID + "x"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := message.Message{Code: codes.HopLimitReached, Payload: []byte(test.payload)}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := (&Forwarder{}).prepareHopLimitResponse(response, testProxyID)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, test.want) {
				t.Fatalf("prepareHopLimitResponse error = %v, want %v", err, test.want)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= uint64(len(separators)) {
				t.Fatalf("allocated %d bytes for a %d-byte payload", allocated, len(test.payload))
			}
		})
	}
}

func TestForwarderRespectsHopLimitDiagnosticPayloadSize(t *testing.T) {
	for _, test := range []struct {
		name string
		max  int
		want string
	}{
		{name: "fits", max: len("proxy data"), want: "proxy data"},
		{name: "does not fit", max: len("proxy data") - 1, want: "data"},
		{name: "unknown path MTU budget", want: "data"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := (&Forwarder{MaxDiagnosticPayloadSize: test.max}).
				prepareHopLimitResponse(message.Message{
					Code:    codes.HopLimitReached,
					Payload: []byte("data"),
					Options: message.Options{{
						ID:    message.ContentFormat,
						Value: []byte{byte(message.TextPlain)},
					}},
				}, "proxy")
			if err != nil {
				t.Fatal(err)
			}
			if got := string(response.Payload); got != test.want {
				t.Fatalf("diagnostic payload = %q, want %q", got, test.want)
			}
			if response.Options.HasOption(message.ContentFormat) {
				t.Fatal("5.08 response has a Content-Format option")
			}
		})
	}
}

func TestForwarderStripsDiagnosticPayloadWhenConfigured(t *testing.T) {
	for _, proxyID := range []string{testProxyID, ""} {
		response, err := (&Forwarder{StripDiagnosticPayload: true}).
			prepareHopLimitResponse(message.Message{
				Code:    codes.HopLimitReached,
				Payload: []byte("proxy-b proxy-origin"),
				Options: message.Options{{
					ID:    message.ContentFormat,
					Value: []byte{byte(message.TextPlain)},
				}},
			}, proxyID)
		if err != nil {
			t.Fatal(err)
		}
		if len(response.Payload) != 0 {
			t.Fatalf("diagnostic payload with proxy ID %q = %q, want empty", proxyID, response.Payload)
		}
		if response.Options.HasOption(message.ContentFormat) {
			t.Fatal("5.08 response has a Content-Format option")
		}
	}
}

func TestSetHopLimitErrorResponseOmitsContentFormat(t *testing.T) {
	response := pool.NewMessage(context.Background())
	response.SetContentFormat(message.TextPlain)

	setHopLimitErrorResponse(response, testProxyID)

	if response.Code() != codes.HopLimitReached {
		t.Fatalf("response code = %v, want 5.08", response.Code())
	}
	if response.Options().HasOption(message.ContentFormat) {
		t.Fatal("5.08 response has a Content-Format option")
	}
	payload, err := response.ReadBody()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(payload), testProxyID; got != want {
		t.Fatalf("diagnostic payload = %q, want %q", got, want)
	}
}

func TestSetHopLimitErrorResponseIncludesIdentifierWithoutBudget(t *testing.T) {
	response := pool.NewMessage(context.Background())

	setHopLimitErrorResponse(response, testProxyID)

	payload, err := response.ReadBody()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(payload), testProxyID; got != want {
		t.Fatalf("diagnostic payload = %q, want %q without a configured budget", got, want)
	}
}

func TestServeCOAPReportsExhaustedHopLimit(t *testing.T) {
	request := pool.NewMessage(context.Background())
	coapRequest := validProtectedProxyRequest(t)
	coapRequest.Options = append(coapRequest.Options, message.Option{
		ID: message.HopLimit, Value: []byte{1},
	})
	sortOptions(coapRequest.Options)
	request.SetMessage(coapRequest)
	response := pool.NewMessage(context.Background())
	writer := &forwarderTestResponseWriter{
		message: response,
		conn:    forwarderTestConn{},
	}
	var reported error
	forwarder := Forwarder{
		ProxyID:                testProxyID,
		StripDiagnosticPayload: true,
		RoundTripper: RoundTripperFunc(func(
			context.Context, oscore.ProxyTarget, message.Message,
		) (message.Message, error) {
			t.Fatal("round trip called for exhausted Hop-Limit")
			return message.Message{}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
		OnError: func(err error) {
			reported = err
		},
	}

	forwarder.ServeCOAP(writer, &mux.Message{Message: request})

	if !errors.Is(reported, ErrHopLimitReached) {
		t.Fatalf("OnError received %v, want ErrHopLimitReached", reported)
	}
	if response.Code() != codes.HopLimitReached {
		t.Fatalf("response code = %v, want 5.08", response.Code())
	}
	if response.Options().HasOption(message.ContentFormat) {
		t.Fatal("5.08 response has a Content-Format option")
	}
	payload, err := response.ReadBody()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(payload), testProxyID; got != want {
		t.Fatalf("diagnostic payload = %q, want %q", got, want)
	}
}

func TestServeCOAPErrorsHaveNoPayload(t *testing.T) {
	for _, test := range []struct {
		name    string
		proxyID string
		code    codes.Code
		want    codes.Code
	}{
		{name: "unsupported method", proxyID: testProxyID, code: codes.GET, want: codes.ProxyingNotSupported},
		{name: "invalid request", proxyID: testProxyID, code: codes.POST, want: codes.BadRequest},
		{name: "invalid configuration", proxyID: "a b", code: codes.POST, want: codes.BadGateway},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := pool.NewMessage(context.Background())
			request.SetCode(test.code)
			response := pool.NewMessage(context.Background())
			forwarder := Forwarder{
				ProxyID:     test.proxyID,
				AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
				RoundTripper: RoundTripperFunc(func(
					context.Context, oscore.ProxyTarget, message.Message,
				) (message.Message, error) {
					t.Fatal("round trip called for a refused request")
					return message.Message{}, nil
				}),
			}
			forwarder.ServeCOAP(
				&forwarderTestResponseWriter{message: response, conn: forwarderTestConn{}},
				&mux.Message{Message: request},
			)
			if response.Code() != test.want {
				t.Fatalf("response code = %v, want %v", response.Code(), test.want)
			}
			if response.Body() != nil || len(response.Options()) != 0 {
				t.Fatalf("error response has a payload or options: %v", response)
			}
		})
	}
}

type forwarderTestResponseWriter struct {
	mux.ResponseWriter
	message *pool.Message
	conn    mux.Conn
}

func (w *forwarderTestResponseWriter) SetResponse(
	code codes.Code,
	_ message.MediaType,
	body io.ReadSeeker,
	opts ...message.Option,
) error {
	w.message.SetCode(code)
	w.message.ResetOptionsTo(opts)
	if body != nil {
		w.message.SetBody(body)
	}
	return nil
}

func (w *forwarderTestResponseWriter) Conn() mux.Conn {
	return w.conn
}

func (w *forwarderTestResponseWriter) Message() *pool.Message {
	return w.message
}

type forwarderTestConn struct {
	mux.Conn
}

func (forwarderTestConn) RemoteAddr() net.Addr {
	return nil
}

func (forwarderTestConn) NetConn() net.Conn {
	return nil
}

func TestLocalProxyIdentifierUsesServerConnectionAddress(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	got := localProxyIdentifier(localAddressTestConn{conn: serverConn})
	if want := serverConn.LocalAddr().String(); got != want {
		t.Fatalf("local proxy identifier = %q, want %q", got, want)
	}
}

func TestLocalProxyIdentifierRejectsWildcardAddress(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	conn := localAddressTestConn{conn: localAddrNetConn{
		Conn:      serverConn,
		localAddr: &net.UDPAddr{IP: net.IPv4zero, Port: 5683},
	}}
	got := localProxyIdentifier(conn)
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if want := net.JoinHostPort(hostname, "5683"); got != want {
		t.Fatalf("local proxy identifier for wildcard address = %q, want %q", got, want)
	}
}

func TestServeCOAPUsesDefaultProxyIDForWildcardListener(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	request := pool.NewMessage(context.Background())
	request.SetMessage(validProtectedProxyRequest(t))
	response := pool.NewMessage(context.Background())
	writer := &forwarderTestResponseWriter{
		message: response,
		conn: localAddressTestConn{conn: localAddrNetConn{
			Conn:      serverConn,
			localAddr: &net.UDPAddr{IP: net.IPv4zero, Port: 5683},
		}},
	}
	roundTripCalled := false
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(
			_ context.Context, _ oscore.ProxyTarget, request message.Message,
		) (message.Message, error) {
			roundTripCalled = true
			return message.Message{Code: codes.Content, Token: request.Token}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}

	forwarder.ServeCOAP(writer, &mux.Message{Message: request})

	if !roundTripCalled {
		t.Fatal("request not forwarded with default wildcard proxy identifier")
	}
	if response.Code() != codes.Content {
		t.Fatalf("response code = %v, want Content", response.Code())
	}
}

func TestServeCOAPIncludesDefaultProxyIDInHopLimitError(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	request := pool.NewMessage(context.Background())
	coapRequest := validProtectedProxyRequest(t)
	coapRequest.Options = append(coapRequest.Options, message.Option{
		ID: message.HopLimit, Value: []byte{1},
	})
	sortOptions(coapRequest.Options)
	request.SetMessage(coapRequest)
	response := pool.NewMessage(context.Background())
	writer := &forwarderTestResponseWriter{
		message: response,
		conn: localAddressTestConn{conn: localAddrNetConn{
			Conn:      serverConn,
			localAddr: &net.UDPAddr{IP: net.IPv4zero, Port: 5683},
		}},
	}
	forwarder := Forwarder{
		RoundTripper: RoundTripperFunc(func(
			context.Context, oscore.ProxyTarget, message.Message,
		) (message.Message, error) {
			t.Fatal("round trip called for exhausted Hop-Limit")
			return message.Message{}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return true },
	}

	forwarder.ServeCOAP(writer, &mux.Message{Message: request})

	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := response.ReadBody()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(payload), net.JoinHostPort(hostname, "5683"); got != want {
		t.Fatalf("diagnostic payload = %q, want %q", got, want)
	}
	if response.Options().HasOption(message.ContentFormat) {
		t.Fatal("5.08 response has a Content-Format option")
	}
}

type localAddressTestConn struct {
	mux.Conn
	conn net.Conn
}

func (c localAddressTestConn) RemoteAddr() net.Addr {
	return nil
}

func (c localAddressTestConn) NetConn() net.Conn {
	return c.conn
}

type localAddrNetConn struct {
	net.Conn
	localAddr net.Addr
}

func (c localAddrNetConn) LocalAddr() net.Addr {
	return c.localAddr
}

// relayedProxyRequest restores the Proxy-Uri a looping proxy would present,
// keeping the outer options the previous hop forwarded.
func relayedProxyRequest(request message.Message) message.Message {
	relayed := message.Message{
		Token:     request.Token,
		Code:      request.Code,
		Type:      request.Type,
		MessageID: request.MessageID,
		Payload:   request.Payload,
	}
	for _, option := range request.Options {
		if option.ID == message.URIHost || option.ID == message.URIPort {
			continue
		}
		relayed.Options = append(relayed.Options, option)
	}
	relayed.Options = append(relayed.Options, message.Option{
		ID:    message.ProxyURI,
		Value: []byte("coap://" + testOriginHost),
	})
	sortOptions(relayed.Options)
	return relayed
}
