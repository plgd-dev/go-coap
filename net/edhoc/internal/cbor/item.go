package cbor

import (
	"encoding/binary"
	"math"

	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
)

// maxItemDepth is how many levels of arrays, maps and tags ParseItem accepts
// below the item it reads. Unlike maxDepth, which bounds EDHOC messages, it only
// keeps the recursion from using up the stack, and is far more than data that
// others encoded needs.
const maxItemDepth = 1024

// An Item is a data item read by ParseItem.
type Item struct {
	major byte
	// arg is the argument of an integer.
	arg uint64
	// items holds the elements of an array, and the keys and values of a map
	// in turn.
	items []Item
}

// ParseItem reads data as one well-formed data item (RFC 8949, Section 5.3.1).
// Unlike Decoder, it accepts every encoding of it: arguments longer than
// necessary, indefinite lengths, map keys in any order, floating-point and
// simple values. It is for data that others encoded and that this side only
// looks into, not for EDHOC messages. Bytes after the item are an error.
func ParseItem(data []byte) (Item, error) {
	p := itemParser{data: data}
	item, err := p.item(0)
	if err != nil {
		return Item{}, err
	}
	if len(p.data) != 0 {
		return Item{}, ErrMalformed
	}
	return item, nil
}

// Int returns the value of an integer that fits in an int64.
func (i Item) Int() (int64, bool) {
	if i.major > majorNeg || i.arg > math.MaxInt64 {
		return 0, false
	}
	v := pkgMath.CastTo[int64](i.arg)
	if i.major == majorNeg {
		return -1 - v, true
	}
	return v, true
}

// IsMap reports whether the item is a map.
func (i Item) IsMap() bool { return i.major == majorMap }

// Array returns the elements of an array.
func (i Item) Array() ([]Item, bool) {
	return i.items, i.major == majorArray
}

// Lookup returns the value of the integer key label of a map. A map that
// repeats the key is not valid (RFC 8949, Section 5.6): ErrMalformed.
func (i Item) Lookup(label int64) (value Item, found bool, err error) {
	if i.major != majorMap {
		return Item{}, false, nil
	}
	for k := 0; k+1 < len(i.items); k += 2 {
		if v, ok := i.items[k].Int(); !ok || v != label {
			continue
		}
		if found {
			return Item{}, false, ErrMalformed
		}
		value, found = i.items[k+1], true
	}
	return value, found, nil
}

type itemParser struct{ data []byte }

// take reads n bytes.
func (p *itemParser) take(n uint64) ([]byte, error) {
	if n > pkgMath.CastTo[uint64](len(p.data)) {
		return nil, ErrMalformed
	}
	size := pkgMath.CastTo[int](n)
	b := p.data[:size]
	p.data = p.data[size:]
	return b, nil
}

// head reads the head of a data item; indefinite tells that its additional
// information is 31.
func (p *itemParser) head() (major byte, arg uint64, indefinite bool, err error) {
	initial, err := p.take(1)
	if err != nil {
		return 0, 0, false, err
	}
	major, ai := initial[0]>>5, initial[0]&0x1f
	switch {
	case ai < 24:
		return major, uint64(ai), false, nil
	case ai == 31:
		return major, 0, true, nil
	case ai > 27:
		return 0, 0, false, ErrMalformed
	}
	b, err := p.take(1 << (ai - 24))
	if err != nil {
		return 0, 0, false, err
	}
	var argument [8]byte
	copy(argument[8-len(b):], b)
	arg = binary.BigEndian.Uint64(argument[:])
	if major == majorSimple && ai == 24 && arg < 32 {
		return 0, 0, false, ErrMalformed
	}
	return major, arg, false, nil
}

// stop consumes the "break" stop code of an indefinite-length item, if it is
// next.
func (p *itemParser) stop() bool {
	if len(p.data) == 0 || p.data[0] != majorSimple<<5|31 {
		return false
	}
	p.data = p.data[1:]
	return true
}

// item reads a data item at the given nesting depth.
func (p *itemParser) item(depth int) (Item, error) {
	if depth > maxItemDepth {
		return Item{}, ErrUnsupported
	}
	major, arg, indefinite, err := p.head()
	if err != nil {
		return Item{}, err
	}
	item := Item{major: major, arg: arg}
	switch major {
	case majorUint, majorNeg, majorSimple:
		if indefinite {
			return Item{}, ErrMalformed
		}
	case majorBytes, majorText:
		err = p.skipString(major, arg, indefinite)
	case majorArray:
		item.items, err = p.items(depth, arg, indefinite)
	case majorMap:
		if arg > math.MaxUint64/2 {
			return Item{}, ErrMalformed
		}
		item.items, err = p.items(depth, 2*arg, indefinite)
		if len(item.items)%2 != 0 {
			return Item{}, ErrMalformed
		}
	case majorTag:
		if indefinite {
			return Item{}, ErrMalformed
		}
		_, err = p.item(depth + 1)
	}
	return item, err
}

// skipString skips the contents of a string: n bytes, or, if indefinite,
// chunks of definite length until the stop code.
func (p *itemParser) skipString(major byte, n uint64, indefinite bool) error {
	if !indefinite {
		_, err := p.take(n)
		return err
	}
	for !p.stop() {
		m, size, chunkIndefinite, err := p.head()
		if err != nil {
			return err
		}
		if m != major || chunkIndefinite {
			return ErrMalformed
		}
		if _, err := p.take(size); err != nil {
			return err
		}
	}
	return nil
}

// items reads the n data items in an array or map at the given nesting depth,
// or, if indefinite, all until the stop code.
func (p *itemParser) items(depth int, n uint64, indefinite bool) ([]Item, error) {
	// Every item takes at least one byte.
	if n > pkgMath.CastTo[uint64](len(p.data)) {
		return nil, ErrMalformed
	}
	var items []Item
	for i := uint64(0); indefinite || i < n; i++ {
		if indefinite && p.stop() {
			break
		}
		item, err := p.item(depth + 1)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}
