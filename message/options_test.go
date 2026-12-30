package message

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/test/net"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPathABC = "/a/b/c"

func TestSetPathFailurePreservesOptions(t *testing.T) {
	for _, tt := range []struct {
		name string
		id   OptionID
		set  func(Options, []byte, string) (Options, int, error)
	}{
		{name: "URI", id: URIPath, set: Options.SetPath},
		{name: "location", id: LocationPath, set: Options.SetLocationPath},
	} {
		for _, failure := range []struct {
			name string
			path string
			err  error
		}{
			{name: "buffer too small", path: "/new/path", err: ErrTooSmall},
			{name: "invalid segment", path: "/" + strings.Repeat("x", 256), err: ErrInvalidValueLength},
		} {
			t.Run(tt.name+"/"+failure.name, func(t *testing.T) {
				opts := make(Options, 0, 8)
				opts = append(opts, Option{ID: tt.id, Value: []byte("old")}, Option{ID: URIQuery, Value: []byte("key=value")})
				want, err := opts.Clone()
				require.NoError(t, err)
				got, used, err := tt.set(opts, nil, failure.path)
				require.ErrorIs(t, err, failure.err)
				require.Equal(t, -1, used)
				require.Equal(t, want, opts)
				require.Equal(t, want, got)
			})
		}
	}
}

func TestResetOptionsToFailurePreservesOptions(t *testing.T) {
	options := make(Options, 0, 4)
	options = append(options, Option{ID: URIPath, Value: []byte("old")}, Option{ID: URIQuery, Value: []byte("existing")})
	before, err := options.Clone()
	require.NoError(t, err)
	input := Options{{ID: URIPath, Value: []byte("new")}, {ID: URIQuery, Value: []byte("long-value")}}
	got, used, err := options.ResetOptionsTo(make([]byte, 3), input)
	require.ErrorIs(t, err, ErrTooSmall)
	require.Equal(t, 13, used)
	require.Equal(t, before, options)
	require.Equal(t, before, got)
}

func TestResetOptionsToManyOptionsWithSameID(t *testing.T) {
	resetTime := func(count int) time.Duration {
		in := make(Options, count, count+1)
		for i := range in {
			in[i] = Option{ID: URIPath, Value: []byte{}}
		}
		in = append(in, Option{ID: Block1, Value: []byte{0x0e}})

		out := make(Options, 0, count+1)
		buf := make([]byte, 16)
		runtime.GC()
		start := time.Now()
		out, used, err := out.ResetOptionsTo(buf, in)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.Equal(t, 1, used)
		require.Equal(t, in, out)
		return elapsed
	}

	// The input grows 16 times. Copying is O(n log n) (about 21 times
	// slower), a quadratic regression would be about 256 times slower. The
	// fastest of several samples filters out scheduler and GC noise of a
	// loaded CI runner, which only ever makes a sample slower.
	const (
		smallCount = 4000
		largeCount = 16 * smallCount
		samples    = 7
		maxRatio   = 64
	)
	minSmall, minLarge := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for range samples {
		minSmall = min(minSmall, resetTime(smallCount))
		minLarge = min(minLarge, resetTime(largeCount))
	}
	require.Less(t, minLarge, maxRatio*minSmall, "small=%v large=%v", minSmall, minLarge)
}

func testFindPositionBytesOption(t *testing.T, options Options, id OptionID, prepend bool, expectedIdx int) int {
	prepIdx, idx := options.findPosition(id)
	if prepend {
		assert.Equal(t, expectedIdx, prepIdx)
	} else {
		assert.Equal(t, expectedIdx, idx)
	}
	return idx
}

func TestFindPositonBytesOption1(t *testing.T) {
	options := make(Options, 0, 10)
	options = append(options, Options{{ID: 11, Value: []byte{97, 98, 99}}}...)
	options, _, _ = options.SetUint32(make([]byte, 4), 60, 128)
	options, _, _ = options.SetUint32(make([]byte, 4), 27, 8)
	_, _, err := options.Find(27)
	require.NoError(t, err)
}

func TestFindObserve(t *testing.T) {
	options := make(Options, 0, 10)
	options = append(options, Options{
		{ID: ETag, Value: []byte{96, 136, 190, 171, 5, 166, 238, 88}},
		{ID: ContentFormat, Value: []byte{}},
		{ID: Block2, Value: []byte{4, 8}},
		{ID: Size2, Value: []byte{19, 136}},
	}...)
	_, _, err := options.Find(Observe)
	require.Error(t, err)
}

func TestETAG(t *testing.T) {
	opts := Options{
		{
			ID:    ETag,
			Value: []byte{238, 32, 201, 23, 231, 160, 183, 145},
		},
		{
			ID:    ContentFormat,
			Value: []byte{},
		},
		{
			ID:    Block2,
			Value: []byte{0x0e},
		},
		{
			ID:    Size2,
			Value: []byte{0x14, 0xd2},
		},
	}
	buf := make([]byte, 1024)
	newOpts := make(Options, 0, len(opts))
	newOpts, n, err := newOpts.ResetOptionsTo(buf, opts)
	require.NoError(t, err)
	require.Equal(t, opts, newOpts)
	require.Equal(t, 11, n)
	buf = buf[n:]

	opts, n, err = newOpts.SetUint32(buf, Size2, uint32(5330))
	require.NoError(t, err)
	require.Equal(t, opts, newOpts)
	require.Equal(t, 2, n)
	buf = buf[n:]

	opts, n, err = newOpts.SetUint32(buf, Block2, uint32(8))
	require.NoError(t, err)
	require.Equal(t, opts, newOpts)
	require.Equal(t, 1, n)

	etag, err := newOpts.GetBytes(ETag)
	require.NoError(t, err)
	require.Equal(t, opts[0].Value, etag)
}

func TestGetPathBufferSize(t *testing.T) {
	type args struct {
		p string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		want    string
	}{
		{
			name: "Empty",
			args: args{p: ""},
		},
		{
			name: "Empty (slash)",
			args: args{p: "/"},
		},
		{
			name: "Empty (multiple slashes)",
			args: args{p: "//////////"},
		},
		{
			name:    "Invalid string",
			args:    args{p: strings.Repeat("a", maxPathValue+1)},
			wantErr: true,
		},
		{
			name: "Basic path",
			args: args{p: testPathABC},
			want: testPathABC,
		},
		{
			name: "Bath with duplicit slashes",
			args: args{p: "/aaa///bbbbbbbbbbbbbb//ccccc/"},
			want: "/aaaa/bbbbbbbbbbbbbb/ccccc",
		},
		{
			name: "Path without first slash",
			args: args{p: "aaaaaaaaaaaaa/bbbbb/ccccccccccccccccccccccccccccccccc/"},
			want: "/aaaaaaaaaaaaa/bbbbb/ccccccccccccccccccccccccccccccccc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, err := GetPathBufferSize(tt.args.p)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			options := make(Options, 0, 10)
			_, used, err := options.SetPath(make([]byte, len(tt.args.p)), tt.args.p)
			require.NoError(t, err)
			require.Equal(t, used, size)
		})
	}
}

func TestGetPathBufferSizeLongPaths(t *testing.T) {
	maxURIPathLen := int(CoapOptionDefs[URIPath].MaxLen)

	for i := 8; i < 16; i++ {
		options := make(Options, 0, 10)
		path := net.RandomValidURLString(i<<i, maxURIPathLen)
		size, err := GetPathBufferSize(path)
		require.NoError(t, err)
		_, used, err := options.SetPath(make([]byte, len(path)), path)
		require.NoError(t, err)
		require.Equal(t, used, size)
	}
}

func TestSetPath(t *testing.T) {
	options := make(Options, 0, 10)
	options, _, err := options.SetPath(make([]byte, 32), "/light/2")
	require.NoError(t, err)
	require.Equal(t, Options{
		{ID: URIPath, Value: []byte("light")},
		{ID: URIPath, Value: []byte("2")},
	}, options)

	marshaled := make([]byte, 128)
	n, err := options.Marshal(marshaled)
	require.NoError(t, err)
	marshaled = marshaled[:n]
	uoptions := make(Options, 0, 10)
	un, err := uoptions.Unmarshal(marshaled, CoapOptionDefs)
	require.NoError(t, err)
	require.Equal(t, n, un)
	require.Equal(t, options, uoptions)
}

func TestSetPathKeepsEmptySegments(t *testing.T) {
	const (
		a = "a"
		b = "b"
	)
	tests := []struct {
		path     string
		segments []string
	}{
		{path: "/a", segments: []string{a}},
		{path: "/a/", segments: []string{a, ""}},
		{path: "/a/b", segments: []string{a, b}},
		{path: "//a/b", segments: []string{"", a, b}},
		{path: "/a//b", segments: []string{a, "", b}},
		{path: "/a/b/", segments: []string{a, b, ""}},
		{path: "//", segments: []string{"", ""}},
		{path: "///", segments: []string{"", "", ""}},
	}
	for _, tt := range tests {
		for _, id := range []OptionID{URIPath, LocationPath} {
			received := make(Options, 0, 10)
			for _, segment := range tt.segments {
				received = received.Add(Option{ID: id, Value: []byte(segment)})
			}
			var path string
			var err error
			if id == LocationPath {
				path, err = received.LocationPath()
			} else {
				path, err = received.Path()
			}
			require.NoError(t, err)
			require.Equal(t, tt.path, path)

			// a buffer of exactly GetPathBufferSize bytes is enough
			size, err := GetPathBufferSize(path)
			require.NoError(t, err)
			require.Equal(t, len(strings.Join(tt.segments, "")), size)
			setPath := Options.SetPath
			if id == LocationPath {
				setPath = Options.SetLocationPath
			}
			forwarded, used, err := setPath(make(Options, 0, 10), make([]byte, size), path)
			require.NoError(t, err)
			require.Equal(t, size, used)
			require.Equal(t, received, forwarded)
			if size > 0 {
				_, _, err = setPath(make(Options, 0, 10), make([]byte, size-1), path)
				require.ErrorIs(t, err, ErrTooSmall)
			}
		}
	}
	for _, id := range []OptionID{URIPath, LocationPath} {
		// A single empty option reads as "/", which encodes as no option.
		// Both forms address the root (RFC 7252, Section 6.5, steps 6-7).
		received := Options{{ID: id, Value: []byte{}}}
		var path string
		var err error
		if id == LocationPath {
			path, err = received.LocationPath()
		} else {
			path, err = received.Path()
		}
		require.NoError(t, err)
		require.Equal(t, "/", path)
		setPath := Options.SetPath
		if id == LocationPath {
			setPath = Options.SetLocationPath
		}
		forwarded, used, err := setPath(received, make([]byte, 32), path)
		require.NoError(t, err)
		require.Zero(t, used)
		require.Empty(t, forwarded)

		// without path options the getters return "" and ErrOptionNotFound, not "/"
		if id == LocationPath {
			path, err = Options{}.LocationPath()
		} else {
			path, err = Options{}.Path()
		}
		require.ErrorIs(t, err, ErrOptionNotFound)
		require.Empty(t, path)
	}
	for _, path := range []string{"", "/"} {
		options, used, err := make(Options, 0, 10).SetPath(make([]byte, 32), path)
		require.NoError(t, err)
		require.Zero(t, used)
		require.Empty(t, options)
	}
}

func TestSetPathKeepsEmptySegmentsWithDotSegments(t *testing.T) {
	tests := []struct {
		path     string
		segments []string
	}{
		{path: "/a/./b/", segments: []string{"a", "b", ""}},
		{path: "/a/.//b", segments: []string{"a", "", "b"}},
		{path: "/a/b/..", segments: []string{"a", ""}},
		{path: "a//b", segments: []string{"a", "", "b"}},
	}
	for _, tt := range tests {
		want := make(Options, 0, len(tt.segments))
		for _, segment := range tt.segments {
			want = want.Add(Option{ID: URIPath, Value: []byte(segment)})
		}
		// a buffer of the exact size is enough, as empty segments use no bytes
		size, err := GetPathBufferSize(tt.path)
		require.NoError(t, err)
		options, used, err := make(Options, 0, 10).SetPath(make([]byte, size), tt.path)
		require.NoError(t, err)
		require.Equal(t, size, used)
		require.Equal(t, want, options)
	}
	for _, path := range []string{"/a/..", "/a/../", "/./"} {
		options, used, err := make(Options, 0, 10).SetPath(make([]byte, 32), path)
		require.NoError(t, err)
		require.Zero(t, used)
		require.Empty(t, options)
	}
}

func TestSetPathEmptyKeepsPath(t *testing.T) {
	for _, id := range []OptionID{URIPath, LocationPath} {
		options := Options{
			{ID: id, Value: []byte("x")},
			{ID: URIQuery, Value: []byte("a=b")},
		}
		want := slices.Clone(options)
		var err error
		var used int
		if id == LocationPath {
			options, used, err = options.SetLocationPath(make([]byte, 32), "")
		} else {
			options, used, err = options.SetPath(make([]byte, 32), "")
		}
		require.NoError(t, err)
		require.Zero(t, used)
		require.Equal(t, want, options)
	}
}

func TestSetPathRootRemovesPath(t *testing.T) {
	for _, id := range []OptionID{URIPath, LocationPath} {
		options := Options{
			{ID: id, Value: []byte("admin")},
			{ID: URIQuery, Value: []byte("a=b")},
		}
		var err error
		var used int
		if id == LocationPath {
			options, used, err = options.SetLocationPath(make([]byte, 32), "/")
		} else {
			options, used, err = options.SetPath(make([]byte, 32), "/")
		}
		require.NoError(t, err)
		require.Zero(t, used)
		require.Equal(t, Options{{ID: URIQuery, Value: []byte("a=b")}}, options)
	}
}

func TestLocationPath(t *testing.T) {
	options := Options{
		{ID: LocationPath, Value: []byte("foo")},
		{ID: LocationPath, Value: []byte("bar")},
	}
	path, err := options.LocationPath()
	require.NoError(t, err)
	require.Equal(t, "/foo/bar", path)
}

func TestPathRejectsInvalidUTF8(t *testing.T) {
	options := Options{{ID: URIPath, Value: []byte{0xbf, 'g'}}}

	_, err := options.Path()
	require.ErrorIs(t, err, ErrInvalidEncoding)
}

func TestPathRejectsSlashInSegment(t *testing.T) {
	// A single segment "a/b" must not be joined into the two-segment path "/a/b".
	options := Options{{ID: URIPath, Value: []byte("a/b")}}
	_, err := options.Path()
	require.ErrorIs(t, err, ErrInvalidEncoding)

	options = Options{{ID: LocationPath, Value: []byte("a/b")}}
	_, err = options.LocationPath()
	require.ErrorIs(t, err, ErrInvalidEncoding)
}

func TestPathRejectsDotSegments(t *testing.T) {
	for _, segment := range []string{".", ".."} {
		t.Run(segment, func(t *testing.T) {
			options := Options{{ID: URIPath, Value: []byte(segment)}}
			_, err := options.Path()
			require.ErrorIs(t, err, ErrInvalidEncoding)

			options = Options{{ID: LocationPath, Value: []byte(segment)}}
			_, err = options.LocationPath()
			require.ErrorIs(t, err, ErrInvalidEncoding)
		})
	}
}

func TestStringSettersRejectDotSegments(t *testing.T) {
	for _, id := range []OptionID{URIPath, LocationPath} {
		for _, segment := range []string{".", ".."} {
			options := Options{{ID: id, Value: []byte("old")}}
			got, _, err := options.SetString(make([]byte, 8), id, segment)
			require.ErrorIs(t, err, ErrInvalidEncoding)
			require.Equal(t, options, got)
			got, _, err = options.AddString(make([]byte, 8), id, segment)
			require.ErrorIs(t, err, ErrInvalidEncoding)
			require.Equal(t, options, got)
		}
	}
	// other options may carry the value
	_, _, err := Options{}.AddString(make([]byte, 8), URIQuery, "..")
	require.NoError(t, err)
}

func TestGetPathBufferSizeResolvesDotSegments(t *testing.T) {
	size, err := GetPathBufferSize("/" + strings.Repeat("x", 300) + "/../a")
	require.NoError(t, err)
	require.Equal(t, 1, size)
	size, err = GetPathBufferSize("/a/./b/..")
	require.NoError(t, err)
	require.Equal(t, 1, size)
}

func TestSetPathResolvesDotSegments(t *testing.T) {
	tests := []struct {
		path     string
		segments []string
	}{
		{path: "/a/b/c/./../../g", segments: []string{"a", "g"}},
		{path: "/fw/../key", segments: []string{"key"}},
		{path: "fw/./cfg", segments: []string{"fw", "cfg"}},
		{path: "/../../psk", segments: []string{"psk"}},
		{path: "/a/..", segments: nil},
		{path: "..", segments: nil},
		{path: "/a/.../b", segments: []string{"a", "...", "b"}},
		{path: "/a/b/..", segments: []string{"a", ""}},
		{path: "/a/.", segments: []string{"a", ""}},
		{path: "/a//b/../c", segments: []string{"a", "", "c"}},
		{path: "//a/../b", segments: []string{"", "b"}},
		{path: "./a", segments: []string{"a"}},
		{path: "/a/..b/.c", segments: []string{"a", "..b", ".c"}},
		// SetPath does not decode percent-encoding
		{path: "/a/%2E%2E/b", segments: []string{"a", "%2E%2E", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			for _, id := range []OptionID{URIPath, LocationPath} {
				options := Options{{ID: id, Value: []byte("old")}}
				var err error
				if id == LocationPath {
					options, _, err = options.SetLocationPath(make([]byte, 32), tt.path)
				} else {
					options, _, err = options.SetPath(make([]byte, 32), tt.path)
				}
				require.NoError(t, err)
				var segments []string
				for _, o := range options {
					require.Equal(t, id, o.ID)
					segments = append(segments, string(o.Value))
				}
				require.Equal(t, tt.segments, segments)
			}
		})
	}
}

func TestSetLocationPath(t *testing.T) {
	options := make(Options, 0, 10)
	options, _, err := options.SetLocationPath(make([]byte, 32), "/light/2")
	require.NoError(t, err)
	require.Equal(t, Options{
		{ID: LocationPath, Value: []byte("light")},
		{ID: LocationPath, Value: []byte("2")},
	}, options)

	marshaled := make([]byte, 128)
	n, err := options.Marshal(marshaled)
	require.NoError(t, err)
	marshaled = marshaled[:n]
	uoptions := make(Options, 0, 10)
	un, err := uoptions.Unmarshal(marshaled, CoapOptionDefs)
	require.NoError(t, err)
	require.Equal(t, n, un)
	require.Equal(t, options, uoptions)
}

func TestFindPositonBytesOption(t *testing.T) {
	options := make(Options, 0, 10)
	testFindPositionBytesOption(t, options, 3, true, -1)
	testFindPositionBytesOption(t, options, 3, false, 0)
	options = append(options, Options{{ID: 1}}...)
	testFindPositionBytesOption(t, options, 0, true, -1)
	testFindPositionBytesOption(t, options, 0, false, 0)
	options = append(options, Options{{ID: 2}}...)
	options = append(options, Options{{ID: 2}}...)
	options = append(options, Options{{ID: 2}}...)
	options = append(options, Options{{ID: 2}}...)
	testFindPositionBytesOption(t, options, 2, true, 0)
	testFindPositionBytesOption(t, options, 2, false, -1)

	options = append(options, Options{{ID: 5}}...)
	testFindPositionBytesOption(t, options, 3, true, 4)
	testFindPositionBytesOption(t, options, 3, false, 5)
	options = append(options, Options{{ID: 5}}...)
	testFindPositionBytesOption(t, options, 5, true, 4)
	testFindPositionBytesOption(t, options, 5, false, -1)

	options = append(options, Options{{ID: 27}}...)
	options = append(options, Options{{ID: 60}}...)
	testFindPositionBytesOption(t, options, 27, false, 8)
	testFindPositionBytesOption(t, options, 60, false, -1)
}

func TestSetBytesOption(t *testing.T) {
	options := make(Options, 0, 10)
	options = options.Set(Option{ID: 0, Value: []byte("0")})
	require.Len(t, options, 1)

	// options = options[:len]
	options = append(options, Options{{ID: 0, Value: []byte("1")}}...)
	options = append(options, Options{{ID: 0, Value: []byte("2")}}...)
	options = append(options, Options{{ID: 0, Value: []byte("3")}}...)
	options = options.Set(Option{ID: 0, Value: []byte("4")})
	require.Len(t, options, 1)

	// options = options[:len]
	options = append(options, Options{{ID: 1, Value: []byte("5")}}...)
	options = options.Set(Option{ID: 1, Value: []byte("6")})
	require.Len(t, options, 2)

	// options = options[:len]
	options = append(options, Options{{ID: 1, Value: []byte("7")}}...)
	options = append(options, Options{{ID: 1, Value: []byte("8")}}...)
	options = options.Set(Option{ID: 1, Value: []byte("9")})
	require.Len(t, options, 2)
	// options = options[:len]
	options = options.Set(Option{ID: 2, Value: []byte("10")})
	require.Len(t, options, 3)
	// options = options[:len]
	options = options.Set(Option{ID: 1, Value: []byte("11")})
	require.Len(t, options, 3)

	v := make([]string, 2)
	n, err := options.GetStrings(1, v)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, []string{"11"}, v[:n])

	// options = options[:len]
}

func testAddBytesOption(t *testing.T, options Options, option Option, expectedIdx int) Options {
	expectedLen := len(options) + 1
	options = options.Add(option)
	require.Len(t, options, expectedLen)
	require.Equal(t, option, options[expectedIdx])
	return options
}

func TestAddBytesOption(t *testing.T) {
	options := make(Options, 0, 10)
	options = testAddBytesOption(t, options, Option{ID: 0, Value: []byte("0")}, 0)
	options = testAddBytesOption(t, options, Option{ID: 0, Value: []byte("1")}, 1)
	options = testAddBytesOption(t, options, Option{ID: 3, Value: []byte("2")}, 2)
	options = testAddBytesOption(t, options, Option{ID: 3, Value: []byte("3")}, 3)
	options = testAddBytesOption(t, options, Option{ID: 1, Value: []byte("4")}, 2)
	v := make([][]byte, 2)
	n, err := options.GetBytess(0, v)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, [][]byte{{0x30}, {0x31}}, v)
}

func testRemoveBytesOption(t *testing.T, options Options, option OptionID, expectedLen int) Options {
	options = options.Remove(option)
	if len(options) != expectedLen {
		t.Fatalf("bad size of options %d, expected %d", len(options), expectedLen)
	}
	// options = options[:len]
	for _, o := range options {
		if o.ID == option {
			t.Fatalf("option %d wasn't removed", option)
		}
	}
	return options
}

func TestRemoveBytesOption(t *testing.T) {
	options := make(Options, 0, 10)
	options = testAddBytesOption(t, options, Option{ID: 0, Value: []byte("0")}, 0)
	options = testAddBytesOption(t, options, Option{ID: 0, Value: []byte("1")}, 1)
	options = testAddBytesOption(t, options, Option{ID: 3, Value: []byte("2")}, 2)
	options = testAddBytesOption(t, options, Option{ID: 3, Value: []byte("3")}, 3)
	options = testAddBytesOption(t, options, Option{ID: 1, Value: []byte("4")}, 2)

	options = testRemoveBytesOption(t, options, 99, 5)
	options = testRemoveBytesOption(t, options, 0, 3)
	options = testAddBytesOption(t, options, Option{ID: 2, Value: []byte("5")}, 1)
	testRemoveBytesOption(t, options, 2, 3)
}

func TestPathOption(t *testing.T) {
	options := make(Options, 0, 10)
	path := testPathABC
	buf := make([]byte, 256)
	options, bufLen, err := options.SetPath(buf, path)
	if err != nil {
		t.Fatalf("unexpected error %d", err)
	}
	if bufLen != 3 {
		t.Fatalf("unexpected length %d", bufLen)
	}

	newPath, err := options.Path()
	if err != nil {
		t.Fatalf("unexpected error %d", err)
	}
	if newPath != path {
		t.Fatalf("unexpected value %v, expected %v", newPath, path)
	}
}

func TestQueryOption(t *testing.T) {
	v := "if=oic.if.baseline"
	buf := make([]byte, len(v))
	var opts Options
	opts, _, err := opts.AddString(buf, URIQuery, v)
	require.NoError(t, err)
	require.True(t, opts.HasOption(URIQuery))
}

func TestGetUint32s(t *testing.T) {
	// Two repeated uint32 options of the same ID, followed by a different option.
	opts := Options{
		{ID: Accept, Value: []byte{0x01}},
		{ID: Accept, Value: []byte{0x02}},
		{ID: Size1, Value: []byte{0xAA}},
	}

	// Result buffer sized exactly to the matched group: must not read the
	// neighbouring Size1 option nor write past the buffer.
	r := make([]uint32, 2)
	n, err := opts.GetUint32s(Accept, r)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, []uint32{1, 2}, r)

	// Requested group positioned last must not index past the options slice.
	r = make([]uint32, 4)
	n, err = opts.GetUint32s(Size1, r)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, uint32(0xAA), r[0])
}

func TestUnmarshalIllegalLengthOptions(t *testing.T) {
	// ETag (elective) with 9-byte value, If-None-Match (critical) with 1-byte value
	data := append([]byte{0x49}, make([]byte, 9)...)
	data = append(data, 0x11, 0x00)
	options := make(Options, 0, 10)
	_, err := options.Unmarshal(data, CoapOptionDefs)
	require.NoError(t, err)
	require.Equal(t, Options{{ID: IfNoneMatch, Value: []byte{0x00}}}, options)
}

func TestUnmarshalEDHOCIgnoresNonEmptyValue(t *testing.T) {
	defsWithEDHOC := make(map[OptionID]OptionDef, len(CoapOptionDefs)+1)
	for id, def := range CoapOptionDefs {
		defsWithEDHOC[id] = def
	}
	defsWithEDHOC[EDHOC] = OptionDef{ValueFormat: ValueEmpty}

	for _, defs := range []map[OptionID]OptionDef{CoapOptionDefs, defsWithEDHOC} {
		encoded := make([]byte, 8)
		n, err := (Options{{ID: EDHOC, Value: []byte{0x01, 0x02}}}).Marshal(encoded)
		require.NoError(t, err)

		decoded := make(Options, 0, 1)
		_, err = decoded.Unmarshal(encoded[:n], defs)
		require.NoError(t, err)
		require.Equal(t, Options{{ID: EDHOC, Value: []byte{0x01, 0x02}}}, decoded)
	}
}

func TestUnmarshalRetainsMalformedHopLimit(t *testing.T) {
	data := []byte{0xD2, 0x03, 1, 1}
	options := make(Options, 0, 1)

	_, err := options.Unmarshal(data, CoapOptionDefs)

	require.NoError(t, err)
	require.Equal(t, Options{{ID: HopLimit, Value: []byte{1, 1}}}, options)
}

func TestRFC9175Options(t *testing.T) {
	options := Options{
		{ID: Echo, Value: []byte{1, 2, 3}},
		{ID: RequestTag, Value: []byte{4, 5}},
		{ID: RequestTag, Value: []byte{6}},
	}
	marshaled := make([]byte, 128)
	n, err := options.Marshal(marshaled)
	require.NoError(t, err)

	decoded := make(Options, 0, len(options))
	decodedLen, err := decoded.Unmarshal(marshaled[:n], CoapOptionDefs)
	require.NoError(t, err)
	require.Equal(t, n, decodedLen)
	require.Equal(t, options, decoded)

	require.Equal(t, Echo, OptionID(252))
	require.Equal(t, RequestTag, OptionID(292))
	require.Equal(t, HopLimit, OptionID(16))
	require.True(t, VerifyOptLen(HopLimit, 1))
	require.False(t, VerifyOptLen(HopLimit, 0))
	require.False(t, VerifyOptLen(HopLimit, 2))
	require.True(t, VerifyOptLen(Echo, 1))
	require.True(t, VerifyOptLen(Echo, 40))
	require.False(t, VerifyOptLen(Echo, 0))
	require.False(t, VerifyOptLen(Echo, 41))
	require.True(t, VerifyOptLen(RequestTag, 0))
	require.True(t, VerifyOptLen(RequestTag, 8))
	require.False(t, VerifyOptLen(RequestTag, 9))
}

func TestUnmarshalRejectsPayloadMarkerWithoutPayload(t *testing.T) {
	// A lone payload marker (0xff) with no payload following it is a message
	// format error (RFC 7252 section 3.1).
	options := make(Options, 0, 10)
	_, err := options.Unmarshal([]byte{0xff}, CoapOptionDefs)
	require.ErrorIs(t, err, ErrPayloadMarkerWithoutPayload)

	// An option followed by a lone payload marker is rejected the same way.
	options = make(Options, 0, 10)
	_, err = options.Unmarshal([]byte{0x11, 0x01, 0xff}, CoapOptionDefs)
	require.ErrorIs(t, err, ErrPayloadMarkerWithoutPayload)

	// A payload marker with a non-empty payload stays valid.
	options = make(Options, 0, 10)
	n, err := options.Unmarshal([]byte{0xff, 0x01}, CoapOptionDefs)
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

func TestMarshalRejectsOverlongOptionValue(t *testing.T) {
	// 269 + 0xffff bytes is the longest value the 16-bit extended length can encode.
	options := Options{{ID: ProxyURI, Value: make([]byte, 269+0xffff)}}
	buf := make([]byte, 70000)
	n, err := options.Marshal(buf)
	require.NoError(t, err)
	require.Equal(t, 4+269+0xffff, n)
	// delta 35 = 13+22, length 269+0xffff
	require.Equal(t, []byte{0xde, 22, 0xff, 0xff}, buf[:4])

	// One byte more would wrap the length to 269 and the remaining 0x10000 bytes,
	// here a Size1 option and a payload, would be decoded as part of the message.
	value := make([]byte, 269+0x10000)
	copy(value[269:], []byte{0xd2, 0x0c, 0x12, 0x34, 0xff, 'x'})
	options = Options{{ID: ProxyURI, Value: value}}
	_, err = options.Marshal(nil)
	require.ErrorIs(t, err, ErrInvalidValueLength)
	_, err = options.Marshal(buf)
	require.ErrorIs(t, err, ErrInvalidValueLength)
}

func TestMarshalRejectsUnsortedOptions(t *testing.T) {
	// Uri-Path(11) before ETag(4) gives the ETag option a negative delta, which
	// was written as 9, so the peer read a Location-Query(20) option instead.
	options := Options{
		{ID: URIPath, Value: []byte("a")},
		{ID: ETag, Value: []byte{1, 2}},
	}
	_, err := options.Marshal(nil)
	require.ErrorIs(t, err, ErrOptionsNotSorted)
	_, err = options.Marshal(make([]byte, 16))
	require.ErrorIs(t, err, ErrOptionsNotSorted)

	// Accept(17) before Uri-Path(11) gave the Uri-Path option delta 10, so its
	// value was read as the value of a Block1(27) option.
	options = Options{
		{ID: Accept, Value: []byte{40}},
		{ID: URIPath, Value: []byte("abc")},
	}
	_, err = options.Marshal(nil)
	require.ErrorIs(t, err, ErrOptionsNotSorted)
	_, err = options.Marshal(make([]byte, 16))
	require.ErrorIs(t, err, ErrOptionsNotSorted)

	_, err = Option{ID: ETag, Value: []byte{1}}.Marshal(make([]byte, 8), URIPath)
	require.ErrorIs(t, err, ErrOptionsNotSorted)

	// A repeated option has a delta of zero and is still marshaled.
	options = Options{
		{ID: URIPath, Value: []byte("a")},
		{ID: URIPath, Value: []byte("b")},
	}
	n, err := options.Marshal(make([]byte, 16))
	require.NoError(t, err)
	require.Equal(t, 4, n)
}

func TestMarshalRejectsNegativeDeltaBoundaries(t *testing.T) {
	// Deltas -1, -2 and -3 used to be written as the nibbles 15, 14 and 13:
	// the reserved value 15 and the extended delta markers 14 and 13.
	for _, back := range []OptionID{1, 2, 3} {
		_, err := Option{ID: ETag, Value: []byte{1}}.Marshal(make([]byte, 8), ETag+back)
		require.ErrorIs(t, err, ErrOptionsNotSorted, "previous ID %d", ETag+back)
		_, err = Option{ID: ETag, Value: []byte{1}}.Marshal(nil, ETag+back)
		require.ErrorIs(t, err, ErrOptionsNotSorted, "previous ID %d", ETag+back)
	}
}

func TestMarshalRejectsUnsortedOptionsAfterShortBuffer(t *testing.T) {
	// The buffer is too short for the first option, so the second one is
	// only measured; its order is still checked.
	options := Options{
		{ID: URIPath, Value: []byte("abcdef")},
		{ID: ETag, Value: []byte{1, 2}},
	}
	_, err := options.Marshal(make([]byte, 2))
	require.ErrorIs(t, err, ErrOptionsNotSorted)
}

func TestMarshalSortedOptionsWithRepeatedIDsRoundTrip(t *testing.T) {
	options := Options{
		{ID: ETag, Value: []byte{1}},
		{ID: URIPath, Value: []byte("a")},
		{ID: URIPath, Value: []byte("b")},
		{ID: URIQuery, Value: []byte("q")},
	}
	buf := make([]byte, 32)
	n, err := options.Marshal(buf)
	require.NoError(t, err)
	got := make(Options, 0, len(options))
	m, err := got.Unmarshal(buf[:n], CoapOptionDefs)
	require.NoError(t, err)
	require.Equal(t, n, m)
	require.Equal(t, options, got)
}

func TestOptionHeaderExtendedLengthBounds(t *testing.T) {
	for _, length := range []int{65804, 65805} {
		t.Run(fmt.Sprintf("length-%d", length), func(t *testing.T) {
			options := Options{{ID: URIQuery, Value: make([]byte, length)}}
			_, err := options.Marshal(nil)
			if length == 65804 {
				require.ErrorIs(t, err, ErrTooSmall)
			} else {
				require.ErrorIs(t, err, ErrInvalidValueLength)
			}
		})
	}
	_, err := marshalOptionHeaderExt(nil, ExtendOptionWordCode, 1<<16)
	require.ErrorIs(t, err, ErrInvalidValueLength)
	_, err = marshalOptionHeaderExt(nil, ExtendOptionWordCode, -1)
	require.ErrorIs(t, err, ErrInvalidValueLength)
}

func TestOptionsSetObserveUses24Bits(t *testing.T) {
	tests := []struct {
		name    string
		observe uint32
		want    uint32
	}{
		{name: "zero", observe: 0, want: 0},
		{name: "one-byte-max", observe: 0xFF, want: 0xFF},
		{name: "two-byte-min", observe: 0x100, want: 0x100},
		{name: "two-byte-max", observe: 0xFFFF, want: 0xFFFF},
		{name: "three-byte-min", observe: 0x10000, want: 0x10000},
		{name: "max", observe: MaxObserve, want: MaxObserve},
		{name: "wrap", observe: MaxObserve + 1, want: 0},
		{name: "after-wrap", observe: MaxObserve + 6, want: 5},
		{name: "max-uint32", observe: ^uint32(0), want: MaxObserve},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options, _, err := make(Options, 0, 1).SetObserve(make([]byte, 4), tt.observe)
			require.NoError(t, err)
			require.Len(t, options, 1)
			require.True(t, VerifyOptLen(Observe, len(options[0].Value)))
			got, err := options.Observe()
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestOptionsUint32SettersLimitObserveTo24Bits(t *testing.T) {
	options, _, err := make(Options, 0, 2).SetUint32(make([]byte, 4), Observe, MaxObserve+6)
	require.NoError(t, err)
	require.Len(t, options, 1)
	require.True(t, VerifyOptLen(Observe, len(options[0].Value)))
	got, err := options.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(5), got)

	options, _, err = make(Options, 0, 2).AddUint32(make([]byte, 4), Observe, ^uint32(0))
	require.NoError(t, err)
	require.Len(t, options, 1)
	require.True(t, VerifyOptLen(Observe, len(options[0].Value)))
	got, err = options.Observe()
	require.NoError(t, err)
	require.Equal(t, MaxObserve, got)

	// Other uint options keep all 32 bits.
	options, _, err = make(Options, 0, 2).SetUint32(make([]byte, 4), MaxAge, ^uint32(0))
	require.NoError(t, err)
	got, err = options.GetUint32(MaxAge)
	require.NoError(t, err)
	require.Equal(t, ^uint32(0), got)
}

func TestOptionsUint32SettersRejectTooLongValues(t *testing.T) {
	// Values that need more bytes than the option allows would be
	// dropped or rejected as unrecognized by the receiver
	// (RFC 7252 section 5.4.3), so the setters reject them up front,
	// like SetBytes does for string options.
	for _, tt := range []struct {
		id    OptionID
		value uint32
	}{
		{URIPort, 70000},
		{ContentFormat, 70000},
		{Accept, 70000},
		{NoResponse, 256},
		{Block2, 0x1000000},
	} {
		options, _, err := make(Options, 0, 2).SetUint32(make([]byte, 4), tt.id, tt.value)
		require.ErrorIs(t, err, ErrInvalidValueLength, "SetUint32(%v, %d)", tt.id, tt.value)
		require.Empty(t, options)

		options, _, err = make(Options, 0, 2).AddUint32(make([]byte, 4), tt.id, tt.value)
		require.ErrorIs(t, err, ErrInvalidValueLength, "AddUint32(%v, %d)", tt.id, tt.value)
		require.Empty(t, options)
	}

	// The largest values that fit are still accepted, and so is any value of
	// an option that is unknown or not a uint.
	const unknownOption = OptionID(65000)
	for _, tt := range []struct {
		id    OptionID
		value uint32
	}{
		{URIPort, 65535},
		{NoResponse, 255},
		{Block2, 0xffffff},
		{Size2, ^uint32(0)},
		{unknownOption, ^uint32(0)},
		{ETag, ^uint32(0)},
	} {
		for name, set := range map[string]func(Options, []byte, OptionID, uint32) (Options, int, error){
			"SetUint32": Options.SetUint32,
			"AddUint32": Options.AddUint32,
		} {
			options, _, err := set(make(Options, 0, 2), make([]byte, 4), tt.id, tt.value)
			require.NoError(t, err, "%v(%v, %d)", name, tt.id, tt.value)
			got, err := options.GetUint32(tt.id)
			require.NoError(t, err)
			require.Equal(t, tt.value, got)
		}
	}
}

func FuzzUnmarshalData(f *testing.F) {
	f.Fuzz(func(_ *testing.T, input_data []byte) {
		uoptions := make(Options, 0, 10)
		_, _ = uoptions.Unmarshal(input_data, CoapOptionDefs)
	})
}

func TestStringOptionLengthIsCheckedBeforeBufferSize(t *testing.T) {
	overlong := []byte(strings.Repeat("q", 256))
	for name, store := range map[string]func(Options, []byte, OptionID, []byte) (Options, int, error){
		"SetBytes": Options.SetBytes,
		"AddBytes": Options.AddBytes,
	} {
		t.Run(name, func(t *testing.T) {
			// An empty buffer would ask for len(overlong) bytes first; the
			// value must be rejected before the caller grows the buffer.
			opts, used, err := store(Options{}, nil, URIQuery, overlong)
			require.ErrorIs(t, err, ErrInvalidValueLength)
			require.Equal(t, -1, used)
			require.Empty(t, opts)
		})
	}
}

func TestEDHOCMediaTypes(t *testing.T) {
	for _, test := range []struct {
		mt   MediaType
		num  int32
		name string
	}{
		{AppEDHOCCBORSeq, 64, "application/edhoc+cbor-seq"},
		{AppCIDEDHOCCBORSeq, 65, "application/cid-edhoc+cbor-seq"},
	} {
		require.Equal(t, MediaType(test.num), test.mt)
		require.Equal(t, test.name, test.mt.String())
		mt, err := ToMediaType(test.name)
		require.NoError(t, err)
		require.Equal(t, test.mt, mt)
		mt, err = MediaTypeFromNumber(test.num)
		require.NoError(t, err)
		require.Equal(t, test.mt, mt)
	}
}
