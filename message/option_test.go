package message

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMediaTypeString(t *testing.T) {
	for i := 0; i < 12000; i++ {
		func(mt int, s string) {
			if v, err := ToMediaType(s); err == nil {
				require.Equal(t, MediaType(mt), v)
			}
		}(i, MediaType(i).String())
	}
}

func TestOptionIDString(t *testing.T) {
	for i := 0; i < 12000; i++ {
		func(oid int, s string) {
			if v, err := ToOptionID(s); err == nil {
				require.Equal(t, OptionID(oid), v)
			}
		}(i, OptionID(i).String())
	}
}

func TestOCFContentFormatVersionOptionDefinitions(t *testing.T) {
	for _, tt := range []struct {
		id   OptionID
		num  uint16
		name string
	}{
		{OCFAcceptContentFormatVersion, 2049, "OCFAcceptContentFormatVersion"},
		{OCFContentFormatVersion, 2053, "OCFContentFormatVersion"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.num, uint16(tt.id))
			require.Equal(t, tt.name, tt.id.String())
			id, err := ToOptionID(tt.name)
			require.NoError(t, err)
			require.Equal(t, tt.id, id)
			// OCF Core Specification section 12.2.5: a uint of exactly 2 bytes.
			def := CoapOptionDefs[tt.id]
			require.Equal(t, ValueUint, def.ValueFormat)
			require.Equal(t, uint32(2), def.MinLen)
			require.Equal(t, uint32(2), def.MaxLen)
			for _, size := range []int{0, 1, 3} {
				require.False(t, VerifyOptLen(tt.id, size), "size=%d", size)
			}
			require.True(t, VerifyOptLen(tt.id, 2))
			// RFC 7252 section 5.4.6: the option number encodes its properties.
			require.Equal(t, OptionID(1), tt.id&1, "critical")
			require.Equal(t, OptionID(0), tt.id&2, "safe-to-forward")
			require.NotEqual(t, OptionID(0x1C), tt.id&0x1E, "part of the cache key")
		})
	}
}
