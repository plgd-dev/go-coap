package edhoc

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
)

// WriteMessage1 returns message_1 (RFC 9528, Section 5.2.2), carrying ead as
// EAD_1.
func (i *Initiator) WriteMessage1(ead ...EAD) ([]byte, error) {
	if i.state != initiatorStart {
		return nil, ErrWrongState
	}
	if err := checkEAD(ead); err != nil {
		return nil, err
	}
	h := &i.h
	x, err := h.ephemeral()
	if err != nil {
		return nil, i.fail(err)
	}
	b := cbor.AppendInt(nil, int64(h.cfg.Method))
	b = appendSuites(b, i.suitesI)
	b = cbor.AppendBytes(b, h.suite.CompactPublicKey(x.PublicKey()))
	b = cbor.AppendID(b, h.cI)
	b = appendEAD(b, ead)
	h.message1 = b
	i.state = initiatorWroteMessage1
	return bytes.Clone(b), nil
}

// ReadMessage1 processes message_1 (RFC 9528, Section 5.2.3) and returns
// what it carries. If Config.GetConfig is set, it is called with ctx. If the
// Initiator selected a cipher suite this side will not use, the error is an
// *Error with code ErrCodeWrongSelectedSuite; send ErrorMessage(err) back so
// the Initiator can try again. If the peer sent an error message instead, the
// error is a *PeerError.
func (r *Responder) ReadMessage1(ctx context.Context, msg []byte) (*Message1Info, error) {
	if r.state != responderStart {
		return nil, ErrWrongState
	}
	if isErrorMessage(msg) {
		// An error message is never answered with one (RFC 9528, Section 6),
		// and a message_1 never parses as an error message.
		var pe *PeerError
		if err := parseErrorMessage(msg); errors.As(err, &pe) {
			return nil, r.fail(pe)
		}
	}
	m, err := r.readMessage1(ctx, msg)
	if err != nil {
		return nil, r.fail(err)
	}
	r.state = responderReadMessage1
	return m, nil
}

// selectSuite returns the selected cipher suite, the last one in SUITES_I, if
// it is the first one in SUITES_I that this side supports (RFC 9528, Section
// 6.3.1).
func (h *handshake) selectSuite(suitesI []Suite) (Suite, error) {
	first := slices.IndexFunc(suitesI, func(s Suite) bool {
		return slices.Contains(h.cfg.Suites, s)
	})
	if first < 0 {
		return 0, &Error{
			Code: ErrCodeWrongSelectedSuite, Suites: slices.Clone(h.cfg.Suites),
			Info: "no cipher suite in SUITES_I is supported",
		}
	}
	if first != len(suitesI)-1 {
		return 0, &Error{
			Code: ErrCodeWrongSelectedSuite, Suites: []Suite{suitesI[first]},
			Info: "a cipher suite preferred over the selected one is supported",
		}
	}
	return suitesI[first], nil
}

// noConfigInfo is the diagnostic of an error message when GetConfig gives no
// usable Config for message_1.
const noConfigInfo = "no configuration for this message_1"

// useGetConfig asks get for the Config that answers m and switches to it.
func (h *handshake) useGetConfig(ctx context.Context, get func(context.Context, *Message1Info) (*Config, error), m *Message1Info, method int64) error {
	// get receives a copy, so that it cannot change what is checked here or
	// what ReadMessage1 returns.
	arg := *m
	arg.Suites = slices.Clone(m.Suites)
	arg.EAD = cloneEAD(m.EAD)
	arg.PeerConnID = bytes.Clone(m.PeerConnID)
	cfg, err := get(ctx, &arg)
	if h.closed {
		return ErrWrongState
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		// message_1 refers to no credential (RFC 9528, Section 6.4).
		return appErr.without(ErrCodeUnknownCredential)
	}
	if err != nil {
		return wrapf(err, noConfigInfo)
	}
	if cfg == nil {
		return failf(noConfigInfo)
	}
	if err := cfg.check(false); err != nil {
		return wrapf(err, noConfigInfo)
	}
	if cfg.Method != m.Method {
		return failf("method %d is not supported", method)
	}
	if !slices.Contains(cfg.Suites, m.Suite) {
		return failf("configuration does not include the selected cipher suite")
	}
	h.cfg = cfg
	return nil
}

func (r *Responder) readMessage1(ctx context.Context, msg []byte) (*Message1Info, error) {
	h := &r.h
	d := cbor.NewDecoder(msg)
	method, err := d.Int()
	if err != nil {
		return nil, wrapf(err, "malformed message_1: METHOD")
	}
	suitesI, err := readSuites(d)
	if err != nil {
		return nil, wrapf(err, "malformed message_1: SUITES_I")
	}
	gX, err := d.Bytes()
	if err != nil {
		return nil, wrapf(err, "malformed message_1: G_X")
	}
	cI, err := d.ID()
	if err != nil {
		return nil, wrapf(err, "malformed message_1: C_I")
	}
	ead, _, err := readEAD(d)
	if err != nil {
		return nil, wrapf(err, "malformed message_1: EAD_1")
	}

	get := h.cfg.GetConfig
	if method < int64(MethodSignSign) || method > int64(MethodStaticStatic) ||
		get == nil && Method(method) != h.cfg.Method {
		return nil, failf("method %d is not supported", method)
	}
	selected, err := h.selectSuite(suitesI)
	if err != nil {
		return nil, err
	}
	h.suite, _ = suiteByID(selected)
	h.peerEph, err = h.suite.ParsePublicKey(gX)
	if err != nil {
		return nil, wrapf(err, "invalid G_X")
	}

	m := &Message1Info{
		Method:     Method(method),
		Suite:      selected,
		Suites:     slices.Clone(suitesI),
		EAD:        slices.DeleteFunc(slices.Clone(ead), func(e EAD) bool { return e.Label == 0 }),
		PeerConnID: bytes.Clone(cI),
	}
	if get != nil {
		if err = h.useGetConfig(ctx, get, m, method); err != nil {
			return nil, err
		}
	}
	if m.EAD, err = h.acceptEAD(ead); err != nil {
		return nil, err
	}
	h.cI = bytes.Clone(cI)
	h.message1 = bytes.Clone(msg)
	return m, nil
}
