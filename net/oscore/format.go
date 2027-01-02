package oscore

import (
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
)

// redactedSecret describes secret material without its value or length.
func redactedSecret(secret []byte) string {
	if len(secret) == 0 {
		return "[empty]"
	}
	return "[redacted]"
}

// idContextText describes an ID Context. A nil one is not the same as an empty
// one: the keys derived with them differ.
func idContextText(idContext []byte, set bool) string {
	if !set {
		return "[absent]"
	}
	return hex.EncodeToString(idContext)
}

// Format implements fmt.Formatter, so that printing the configuration does not
// disclose MasterSecret and MasterSalt. The text is the same for every verb.
// The fmt package does not call Format for a ContextConfig in an unexported
// field of another struct, nor for the verbs %p and %w, which are not valid for
// a ContextConfig.
func (cfg ContextConfig) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "oscore.ContextConfig"+cfg.LogValue().String())
}

// LogValue implements slog.LogValuer, so that logging the configuration does
// not disclose MasterSecret and MasterSalt. Encoders that do not use it, such
// as encoding/json, still write both. That includes slog.JSONHandler when it
// logs a struct, slice or map that contains a ContextConfig. A struct that embeds
// a ContextConfig gets this method and Format too, so that its other fields are
// left out. Do not log a nil *ContextConfig: the log/slog package then writes an
// error in place of the value.
func (cfg ContextConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Uint64("Algorithm", uint64(cfg.Algorithm)),
		slog.String("MasterSecret", redactedSecret(cfg.MasterSecret)),
		slog.String("MasterSalt", redactedSecret(cfg.MasterSalt)),
		slog.String("IDContext", idContextText(cfg.IDContext, cfg.IDContext != nil)),
		slog.String("SenderID", hex.EncodeToString(cfg.SenderID)),
		slog.String("RecipientID", hex.EncodeToString(cfg.RecipientID)),
		slog.Uint64("SenderSequenceNumber", cfg.SenderSequenceNumber),
		slog.Bool("SenderSequenceStore", cfg.SenderSequenceStore != nil),
		slog.Uint64("ReplayWindowSize", uint64(cfg.ReplayWindowSize)),
		slog.Bool("ReplayWindowStore", cfg.ReplayWindowStore != nil),
		slog.Uint64("QBlock2ObserveWindowSize", cfg.QBlock2ObserveWindowSize),
		slog.Bool("UnsafeVolatileSenderSequence", cfg.UnsafeVolatileSenderSequence),
		slog.Bool("AcceptReplayStateLoss", cfg.AcceptReplayStateLoss),
		slog.Bool("FreshResponsePartialIV", cfg.FreshResponsePartialIV),
		slog.Bool("RequireEchoRecovery", cfg.RequireEchoRecovery),
	)
}

// Format implements fmt.Formatter. It prints only the algorithm and the
// identifiers of the context, and leaves out derived and mutable state.
func (c *Context) Format(f fmt.State, _ rune) {
	if c == nil {
		_, _ = io.WriteString(f, "<nil>")
		return
	}
	_, _ = io.WriteString(f, "oscore.Context"+c.LogValue().String())
}

// LogValue implements slog.LogValuer with the same content as Format.
func (c *Context) LogValue() slog.Value {
	if c == nil {
		return slog.AnyValue(nil)
	}
	return slog.GroupValue(
		slog.Uint64("Algorithm", uint64(c.algorithm)),
		slog.String("IDContext", idContextText(c.idContext, c.idContextSet)),
		slog.String("SenderID", hex.EncodeToString(c.senderID)),
		slog.String("RecipientID", hex.EncodeToString(c.recipientID)),
	)
}
