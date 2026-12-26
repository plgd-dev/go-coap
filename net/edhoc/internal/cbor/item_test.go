package cbor

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"
	"testing"
)

func parseHex(t *testing.T, s string) (Item, error) {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return ParseItem(b)
}

func TestParseItemLookup(t *testing.T) {
	for _, s := range []string{
		"a2016161044102",                               // sorted keys
		"a2044102016161",                               // unsorted
		"a2180441021801" + "6161",                      // longer heads than needed
		"bf044102016161ff",                             // indefinite map
		"a3044102016161fb" + "3ff0000000000000" + "00", // float key
		"a30141020441020ac1fb41d0000000000000",         // tagged float value
	} {
		item, err := parseHex(t, s)
		if err != nil {
			t.Errorf("%s: %v", s, err)
			continue
		}
		if _, found, err := item.Lookup(4); !item.IsMap() || !found || err != nil {
			t.Errorf("%s: found %v, error %v", s, found, err)
		}
		if _, found, err := item.Lookup(5); found || err != nil {
			t.Errorf("%s: found missing key %v, error %v", s, found, err)
		}
	}
	item, err := parseHex(t, "a201020102")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := item.Lookup(1); !errors.Is(err, ErrMalformed) {
		t.Errorf("repeated key: %v", err)
	}
}

func TestParseItemValues(t *testing.T) {
	for s, want := range map[string]int64{"02": 2, "1802": 2, "1b0000000000000002": 2, "26": -7, "3806": -7, "3b7fffffffffffffff": -1 << 63} {
		item, err := parseHex(t, s)
		if v, ok := item.Int(); err != nil || !ok || v != want {
			t.Errorf("%s: %d %v %v, want %d", s, v, ok, err, want)
		}
	}
	for _, s := range []string{"1b8000000000000000", "3b8000000000000000", "6161", "f4"} {
		item, err := parseHex(t, s)
		if _, ok := item.Int(); err != nil || ok {
			t.Errorf("%s is an int64: %v, error %v", s, ok, err)
		}
	}
	for s, want := range map[string]int{"80": 0, "820102": 2, "9f0102ff": 2, "9fff": 0, "825f41014102ff7f6161ff": 2} {
		item, err := parseHex(t, s)
		if items, ok := item.Array(); err != nil || !ok || len(items) != want {
			t.Errorf("%s: %d items, %v, %v, want %d", s, len(items), ok, err, want)
		}
	}
}

func TestParseItemMalformed(t *testing.T) {
	for _, s := range []string{
		"", "18", "1c", "1f", "3f", "4201", "8201", "a101", "a1", "ff", "0000", "81ff", "a101ff", "bf01ff", "9f01",
		"5f6161ff", "5f5f4101ffff", "5f41", "c1", "c1ff", "df01", "f801", "fa0000", "bbffffffffffffffff", "9bffffffffffffffff",
	} {
		if _, err := parseHex(t, s); !errors.Is(err, ErrMalformed) {
			t.Errorf("%q: %v, want %v", s, err, ErrMalformed)
		}
	}
	// maxItemDepth arrays below the top-level one, the last one empty.
	nested := bytes.Repeat([]byte{0x81}, maxItemDepth)
	for _, last := range [][]byte{{0x80}, {0x9f, 0xff}, {0x01}} {
		if _, err := ParseItem(slices.Concat(nested, last)); err != nil {
			t.Errorf("%d levels ending with %x: %v", maxItemDepth, last, err)
		}
		if _, err := ParseItem(slices.Concat(nested, []byte{0x81}, last)); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%d levels ending with %x: %v, want %v", maxItemDepth+1, last, err, ErrUnsupported)
		}
	}
	deep := make([]byte, 100000)
	for i := range deep {
		deep[i] = 0x81
	}
	if _, err := ParseItem(deep); !errors.Is(err, ErrUnsupported) {
		t.Errorf("deep nesting: %v, want %v", err, ErrUnsupported)
	}
}

func FuzzParseItem(f *testing.F) {
	f.Add([]byte{0xa1, 0x08, 0xa1, 0x01, 0xa1, 0x04, 0x81, 0x02})
	f.Add([]byte{0xbf, 0x01, 0x9f, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, err := ParseItem(data)
		// What the strict decoder reads is well-formed.
		d := NewDecoder(data)
		if _, rawErr := d.Raw(); rawErr == nil && d.Done() && err != nil {
			t.Errorf("ParseItem(%x): %v", data, err)
		}
	})
}
