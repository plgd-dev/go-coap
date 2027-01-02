package oscore

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func formatTestConfig() ContextConfig {
	return ContextConfig{
		MasterSecret:                 []byte("format test master secret"),
		MasterSalt:                   []byte("format test salt"),
		SenderID:                     []byte{0xc1, 0x1e},
		RecipientID:                  []byte{0x5e, 0x12},
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
	}
}

// requireNoBytes fails if output contains value as text or in one of the
// encodings in which fmt, slog and encoding/json write a byte slice.
func requireNoBytes(t *testing.T, output, name string, value []byte) {
	t.Helper()
	hexList := fmt.Sprintf("%#v", value)
	hexList = strings.TrimSuffix(strings.TrimPrefix(hexList, "[]byte{"), "}")
	for encoding, encoded := range map[string]string{
		"text":           string(value),
		"decimal list":   strings.Trim(fmt.Sprintf("%d", value), "[]"),
		"hex list":       hexList,
		"hex":            hex.EncodeToString(value),
		"upper-case hex": strings.ToUpper(hex.EncodeToString(value)),
		"spaced hex":     fmt.Sprintf("% x", value),
		"base64":         base64.RawStdEncoding.EncodeToString(value),
	} {
		if strings.Contains(output, encoded) {
			t.Errorf("output contains %s as %s: %s", name, encoding, output)
		}
	}
}

// formatOutputs returns value as written by fmt with each verb and by the slog
// handlers.
func formatOutputs(value any) map[string]string {
	outputs := make(map[string]string)
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "% x", "%d"} {
		outputs[verb] = fmt.Sprintf(verb, value)
	}
	var text, json bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("test", "value", value)
	slog.New(slog.NewJSONHandler(&json, nil)).Info("test", "value", value)
	outputs["slog text"] = text.String()
	outputs["slog JSON"] = json.String()
	return outputs
}

func TestContextConfigFormatRedactsSecrets(t *testing.T) {
	cfg := formatTestConfig()
	for name, value := range map[string]any{"value": cfg, "pointer": &cfg} {
		for format, output := range formatOutputs(value) {
			t.Run(name+" "+format, func(t *testing.T) {
				requireNoBytes(t, output, "MasterSecret", cfg.MasterSecret)
				requireNoBytes(t, output, "MasterSalt", cfg.MasterSalt)
				if !strings.Contains(output, "c11e") || !strings.Contains(output, "5e12") {
					t.Errorf("output lacks the sender or the recipient ID: %s", output)
				}
			})
		}
	}
}

func TestContextConfigFormatInExportedField(t *testing.T) {
	cfg := formatTestConfig()
	type settings struct {
		Name   string
		OSCORE ContextConfig
	}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		output := fmt.Sprintf(verb, settings{Name: "peer", OSCORE: cfg})
		requireNoBytes(t, output, "MasterSecret", cfg.MasterSecret)
		requireNoBytes(t, output, "MasterSalt", cfg.MasterSalt)
	}
}

func TestContextConfigFormatTellsEmptyFromSet(t *testing.T) {
	cfg := formatTestConfig()
	cfg.MasterSalt = nil
	output := fmt.Sprint(cfg)
	if !strings.Contains(output, "MasterSecret=[redacted]") || !strings.Contains(output, "MasterSalt=[empty]") {
		t.Fatalf("unexpected secret markers: %s", output)
	}
}

// Contexts that differ only in the ID Context are told apart, also an absent one
// from an empty one.
func TestFormatTellsIDContext(t *testing.T) {
	for want, idContext := range map[string][]byte{
		"IDContext=[absent]": nil,
		"IDContext= ":        {},
		"IDContext=aabb ":    {0xaa, 0xbb},
	} {
		cfg := formatTestConfig()
		cfg.IDContext = idContext
		ctx, err := NewContext(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, output := range []string{fmt.Sprint(cfg), fmt.Sprint(ctx)} {
			if !strings.Contains(output, want) {
				t.Errorf("output lacks %q: %s", want, output)
			}
		}
	}
}

func TestContextFormatLeavesOutDerivedState(t *testing.T) {
	cfg := formatTestConfig()
	cfg.AcceptReplayStateLoss = false
	cfg.RequireEchoRecovery = true
	ctx, err := NewContext(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for format, output := range formatOutputs(ctx) {
		t.Run(format, func(t *testing.T) {
			requireNoBytes(t, output, "commonIV", ctx.commonIV)
			requireNoBytes(t, output, "senderContextFingerprint", ctx.senderContextFingerprint[:])
			requireNoBytes(t, output, "replayRecoveryEcho", ctx.replayRecoveryEcho)
			if !strings.Contains(output, "c11e") || !strings.Contains(output, "5e12") {
				t.Errorf("output lacks the sender or the recipient ID: %s", output)
			}
		})
	}
}

func TestNilContextFormat(t *testing.T) {
	var ctx *Context
	for format, output := range formatOutputs(ctx) {
		want := "<nil>"
		switch format {
		case "slog text":
			want = "value=<nil>"
		case "slog JSON":
			want = `"value":null`
		}
		if !strings.Contains(output, want) || strings.Contains(output, "panic") {
			t.Errorf("%s of a nil context = %q, want %q", format, output, want)
		}
	}
}
