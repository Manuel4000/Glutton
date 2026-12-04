// Package torrent is a from-scratch BitTorrent client tuned for download speed:
// trackers (HTTP/UDP), DHT, PEX, magnet metadata exchange, fast extension,
// message stream encryption, web seeds, rarest-first + endgame picking.
package torrent

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
)

var errBencode = errors.New("invalid bencode")

type decoder struct {
	b         []byte
	i         int
	depth     int
	infoStart int
	infoEnd   int
}

// Decode parses one bencoded value. Byte strings decode to string,
// integers to int64, lists to []any and dictionaries to map[string]any.
func Decode(b []byte) (any, error) {
	v, _, err := DecodePrefix(b)
	return v, err
}

// DecodePrefix decodes one value and returns how many bytes it used
// (ut_metadata messages carry raw data after the dictionary).
func DecodePrefix(b []byte) (any, int, error) {
	d := &decoder{b: b, infoStart: -1}
	v, err := d.value()
	return v, d.i, err
}

// decodeWithInfo also returns the raw bytes of the top-level "info" value.
func decodeWithInfo(b []byte) (any, []byte, error) {
	d := &decoder{b: b, infoStart: -1}
	v, err := d.value()
	if err != nil {
		return nil, nil, err
	}
	var raw []byte
	if d.infoStart >= 0 {
		raw = b[d.infoStart:d.infoEnd]
	}
	return v, raw, nil
}

func (d *decoder) value() (any, error) {
	if d.i >= len(d.b) {
		return nil, errBencode
	}
	if d.depth > 64 {
		return nil, errors.New("bencode nested too deeply")
	}
	switch c := d.b[d.i]; {
	case c == 'i':
		end := bytes.IndexByte(d.b[d.i+1:], 'e')
		if end < 0 {
			return nil, errBencode
		}
		n, err := strconv.ParseInt(string(d.b[d.i+1:d.i+1+end]), 10, 64)
		if err != nil {
			return nil, errBencode
		}
		d.i += end + 2
		return n, nil
	case c == 'l':
		d.i++
		d.depth++
		list := []any{}
		for {
			if d.i >= len(d.b) {
				return nil, errBencode
			}
			if d.b[d.i] == 'e' {
				d.i++
				d.depth--
				return list, nil
			}
			v, err := d.value()
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
	case c == 'd':
		d.i++
		d.depth++
		m := map[string]any{}
		for {
			if d.i >= len(d.b) {
				return nil, errBencode
			}
			if d.b[d.i] == 'e' {
				d.i++
				d.depth--
				return m, nil
			}
			k, err := d.str()
			if err != nil {
				return nil, err
			}
			start := d.i
			v, err := d.value()
			if err != nil {
				return nil, err
			}
			if d.depth == 1 && k == "info" && d.infoStart < 0 {
				d.infoStart, d.infoEnd = start, d.i
			}
			m[k] = v
		}
	case c >= '0' && c <= '9':
		return d.str()
	}
	return nil, errBencode
}

func (d *decoder) str() (string, error) {
	colon := bytes.IndexByte(d.b[d.i:], ':')
	if colon < 0 || colon > 20 {
		return "", errBencode
	}
	n, err := strconv.Atoi(string(d.b[d.i : d.i+colon]))
	if err != nil || n < 0 {
		return "", errBencode
	}
	start := d.i + colon + 1
	if start+n > len(d.b) || start+n < start {
		return "", errBencode
	}
	d.i = start + n
	return string(d.b[start : start+n]), nil
}

// Raw is pre-encoded bencode inserted verbatim.
type Raw []byte

// Encode bencodes v (string, []byte, ints, []any, []string, map[string]any, Raw).
func Encode(v any) []byte {
	var buf bytes.Buffer
	encode(&buf, v)
	return buf.Bytes()
}

func encode(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case Raw:
		b.Write(x)
	case string:
		b.WriteString(strconv.Itoa(len(x)))
		b.WriteByte(':')
		b.WriteString(x)
	case []byte:
		b.WriteString(strconv.Itoa(len(x)))
		b.WriteByte(':')
		b.Write(x)
	case int:
		fmt.Fprintf(b, "i%de", x)
	case int64:
		fmt.Fprintf(b, "i%de", x)
	case bool:
		if x {
			b.WriteString("i1e")
		} else {
			b.WriteString("i0e")
		}
	case []any:
		b.WriteByte('l')
		for _, e := range x {
			encode(b, e)
		}
		b.WriteByte('e')
	case []string:
		b.WriteByte('l')
		for _, e := range x {
			encode(b, e)
		}
		b.WriteByte('e')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('d')
		for _, k := range keys {
			encode(b, k)
			encode(b, x[k])
		}
		b.WriteByte('e')
	default:
		panic(fmt.Sprintf("bencode: unsupported type %T", v))
	}
}

func dstr(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func dint(m map[string]any, k string) (int64, bool) {
	n, ok := m[k].(int64)
	return n, ok
}

func ddict(m map[string]any, k string) map[string]any {
	d, _ := m[k].(map[string]any)
	return d
}

func dlist(m map[string]any, k string) []any {
	l, _ := m[k].([]any)
	return l
}
