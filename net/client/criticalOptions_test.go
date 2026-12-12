package client

import (
	"strings"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/stretchr/testify/require"
)

func TestGetUnknownCriticalOptions(t *testing.T) {
	options := message.Options{
		{ID: message.URIPath, Value: []byte("store")},
		{ID: 12, Value: []byte{0x01}},
		{ID: 13, Value: []byte{0x01}},
		{ID: 13, Value: []byte{0x02}},
		{ID: 99, Value: []byte{0x01}},
		{ID: 100, Value: []byte{0x01}},
	}

	unknownCriticalOpts := GetUnknownCriticalOptions(options)
	require.Equal(t, []message.OptionID{13, 99}, unknownCriticalOpts)
}

func TestGetUnknownCriticalOptionsIllegalLength(t *testing.T) {
	options := message.Options{
		{ID: message.IfNoneMatch, Value: []byte{0x00}},
		{ID: message.URIPath, Value: make([]byte, 256)},
		{ID: message.ETag, Value: make([]byte, 9)},
	}

	unknownCriticalOpts := GetUnknownCriticalOptions(options)
	require.Equal(t, []message.OptionID{message.IfNoneMatch, message.URIPath}, unknownCriticalOpts)
}

func TestGetUnknownCriticalOptionsOCFContentFormatVersion(t *testing.T) {
	// OCF devices send both options with every request: value 0x0800 is OCF 1.0.
	// OCF Core Specification section 12.2.5 requires exactly 2 bytes.
	ocfVersion := []byte{0x08, 0x00}
	ocfIDs := []message.OptionID{message.OCFAcceptContentFormatVersion, message.OCFContentFormatVersion}
	for _, id := range ocfIDs {
		for _, tc := range []struct {
			name  string
			opts  message.Options
			wantU []message.OptionID
		}{
			{name: "length 0", opts: message.Options{{ID: id, Value: []byte{}}}, wantU: []message.OptionID{id}},
			{name: "length 1", opts: message.Options{{ID: id, Value: []byte{0x08}}}, wantU: []message.OptionID{id}},
			{name: "length 2", opts: message.Options{{ID: id, Value: ocfVersion}}},
			// 0x00 0x08 0x00 is a valid uint (0x0800 with a leading zero), but its
			// length makes the option unrecognized (RFC 7252 section 5.4.3).
			{name: "length 3", opts: message.Options{{ID: id, Value: []byte{0x00, 0x08, 0x00}}}, wantU: []message.OptionID{id}},
			// The option is not repeatable (RFC 7252 section 5.4.5).
			{name: "repeated", opts: message.Options{{ID: id, Value: ocfVersion}, {ID: id, Value: ocfVersion}}, wantU: []message.OptionID{id}},
		} {
			t.Run(id.String()+"/"+tc.name, func(t *testing.T) {
				got := GetUnknownCriticalOptions(tc.opts)
				if tc.wantU == nil {
					require.Empty(t, got)
					return
				}
				require.Equal(t, tc.wantU, got)
			})
		}
	}

	t.Run("both with Uri-Path", func(t *testing.T) {
		require.Empty(t, GetUnknownCriticalOptions(message.Options{
			{ID: message.URIPath, Value: []byte("oic")},
			{ID: message.OCFAcceptContentFormatVersion, Value: ocfVersion},
			{ID: message.OCFContentFormatVersion, Value: ocfVersion},
		}))
	})
	t.Run("both with length 3", func(t *testing.T) {
		require.Equal(t, ocfIDs, GetUnknownCriticalOptions(message.Options{
			{ID: message.OCFAcceptContentFormatVersion, Value: []byte{0x00, 0x08, 0x00}},
			{ID: message.OCFContentFormatVersion, Value: []byte{0x00, 0x08, 0x00}},
		}))
	})
}

func TestOSCOREIsRejectedUntilProtectionProcessingIsEnabled(t *testing.T) {
	require.Equal(t,
		[]message.OptionID{message.OSCORE},
		GetUnknownCriticalOptions(message.Options{{ID: message.OSCORE, Value: []byte{0x01}}}),
	)
}

func TestGetUnknownCriticalOptionsRepeated(t *testing.T) {
	options := message.Options{
		{ID: message.IfMatch, Value: []byte{0x01}},
		{ID: message.IfMatch, Value: []byte{0x02}},
		{ID: message.URIHost, Value: []byte("a")},
		{ID: message.URIHost, Value: []byte("b")},
		{ID: message.URIPath, Value: []byte("a")},
		{ID: message.URIPath, Value: []byte("b")},
		{ID: message.URIQuery, Value: []byte("a")},
		{ID: message.URIQuery, Value: []byte("b")},
		{ID: message.Accept, Value: []byte{0x00}},
		{ID: message.Accept, Value: []byte{0x00}},
		{ID: message.Accept, Value: []byte{0x00}},
		{ID: message.Block1, Value: []byte{0x0e}},
		{ID: message.Block1, Value: []byte{0x16}},
		{ID: message.QBlock2, Value: []byte{0x06}},
		{ID: message.QBlock2, Value: []byte{0x16}},
	}

	unknownCriticalOpts := GetUnknownCriticalOptionsWithQBlock(options, true)
	require.Equal(t, []message.OptionID{message.URIHost, message.Accept, message.Block1}, unknownCriticalOpts)
}

func TestFormatUnknownCriticalOptionsDiagnostic(t *testing.T) {
	diagnostic := FormatUnknownCriticalOptionsDiagnostic([]message.OptionID{13, 99})
	require.Equal(t, "unknown critical option(s): 13,99", diagnostic)
}

func TestFormatBoundedUnknownCriticalOptionsDiagnostic(t *testing.T) {
	opts := []message.OptionID{9, 1001, 1003, 65001}
	full := FormatUnknownCriticalOptionsDiagnostic(opts)
	require.Equal(t, full, string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, len(full))))
	require.Equal(t, full, string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, len(full)+10)))
	for maxSize := -1; maxSize < len(full); maxSize++ {
		diagnostic := string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, maxSize))
		require.LessOrEqual(t, len(diagnostic), max(maxSize, 0), "maxSize=%d diagnostic=%q", maxSize, diagnostic)
		if diagnostic != "" && diagnostic != "9,1001,1003,65001" {
			require.True(t, strings.HasSuffix(diagnostic, ",..."), "maxSize=%d diagnostic=%q", maxSize, diagnostic)
		}
	}
	require.Equal(t, "9,1001,1003,65001", string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, len("unknown critical option(s): 9,..."))))
	require.Nil(t, FormatBoundedUnknownCriticalOptionsDiagnostic(nil, 100))
}

func TestFormatBoundedUnknownCriticalOptionsDiagnosticWithoutPrefix(t *testing.T) {
	single := []message.OptionID{9}
	full := FormatUnknownCriticalOptionsDiagnostic(single)
	require.Nil(t, FormatBoundedUnknownCriticalOptionsDiagnostic(single, 0))
	for maxSize := 1; maxSize < len(full); maxSize++ {
		// A complete list is never marked as truncated.
		require.Equal(t, "9", string(FormatBoundedUnknownCriticalOptionsDiagnostic(single, maxSize)), "maxSize=%d", maxSize)
	}
	require.Equal(t, full, string(FormatBoundedUnknownCriticalOptionsDiagnostic(single, len(full))))

	opts := []message.OptionID{9, 1001, 65001}
	require.Nil(t, FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 4))
	require.Equal(t, "9,...", string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 5)))
	require.Equal(t, "9,...", string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 9)))
	require.Equal(t, "9,1001,...", string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 10)))
	require.Equal(t, "9,1001,65001", string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 12)))
	// A complete list without the prefix is preferred to a truncated one with it.
	require.Equal(t, "9,1001,65001", string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 39)))
	require.Equal(t, FormatUnknownCriticalOptionsDiagnostic(opts), string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, 40)))

	many := []message.OptionID{9}
	for id := message.OptionID(1001); id < 1041; id += 2 {
		many = append(many, id)
	}
	require.Equal(t, "unknown critical option(s): 9,1001,...", string(FormatBoundedUnknownCriticalOptionsDiagnostic(many, 38)))
}

func TestFormatBoundedUnknownCriticalOptionsDiagnosticManyOptions(t *testing.T) {
	opts := make([]message.OptionID, 0, 100000)
	for i := range 100000 {
		opts = append(opts, message.OptionID(1001+2*(i%30000)))
	}
	const maxSize = 64
	allocs := testing.AllocsPerRun(10, func() {
		diagnostic := FormatBoundedUnknownCriticalOptionsDiagnostic(opts, maxSize)
		if len(diagnostic) > maxSize {
			panic("diagnostic exceeds maxSize")
		}
	})
	// The full list is never formatted: allocations do not grow with it.
	require.LessOrEqual(t, allocs, float64(8))
	diagnostic := string(FormatBoundedUnknownCriticalOptionsDiagnostic(opts, maxSize))
	require.LessOrEqual(t, len(diagnostic), maxSize)
	require.True(t, strings.HasPrefix(diagnostic, "unknown critical option(s): 1001,"), diagnostic)
	require.True(t, strings.HasSuffix(diagnostic, ",..."), diagnostic)
}
