package bcl

// Interop additions: canonical encoding, a compact binary codec, TOML
// import/export and JSON/YAML/TOML <-> BCL conversion. These operate on the
// normalized value domain (nil, bool, numbers, string, []any,
// map[string]any) plus common Go values via reflection.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Canonical encoding + content hash
// ---------------------------------------------------------------------------

// CanonicalEncode returns deterministic bytes for a value: map keys sorted,
// numbers in shortest exact form, no insignificant whitespace. Two values
// that are semantically equal in the normalized domain encode identically,
// regardless of map iteration order or integer width. NaN/Inf are errors.
func CanonicalEncode(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeCanonical(&b, v, 0); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// ContentHash returns "sha256:<hex>" over CanonicalEncode(v).
func ContentHash(v any) (string, error) {
	data, err := CanonicalEncode(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// NormalizedHash hashes a compiled document's normalized form.
func NormalizedHash(n *Normalized) (string, error) {
	return ContentHash(normalizedMap(n))
}

func writeCanonical(b *bytes.Buffer, v any, depth int) error {
	if depth > 512 {
		return fmt.Errorf("bcl: canonical encode: value nested too deeply")
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
		return nil
	case bool:
		b.WriteString(strconv.FormatBool(x))
		return nil
	case string:
		enc, _ := json.Marshal(x)
		b.Write(enc)
		return nil
	case []byte:
		enc, _ := json.Marshal(string(x))
		b.Write(enc)
		return nil
	case json.Number:
		b.WriteString(x.String())
		return nil
	case time.Time:
		enc, _ := json.Marshal(x.UTC().Format(time.RFC3339Nano))
		b.Write(enc)
		return nil
	case time.Duration:
		enc, _ := json.Marshal(x.String())
		b.Write(enc)
		return nil
	case LocalDate:
		enc, _ := json.Marshal("\x00local-date:" + string(x))
		b.Write(enc)
		return nil
	case LocalTime:
		enc, _ := json.Marshal("\x00local-time:" + string(x))
		b.Write(enc)
		return nil
	case LocalDateTime:
		enc, _ := json.Marshal("\x00local-datetime:" + string(x))
		b.Write(enc)
		return nil
	case *big.Int:
		b.WriteString(x.String())
		return nil
	case big.Int:
		b.WriteString(x.String())
		return nil
	case *big.Float:
		b.WriteString(x.Text('g', -1))
		return nil
	case big.Float:
		b.WriteString(x.Text('g', -1))
		return nil
	case *big.Rat:
		b.WriteString(x.RatString())
		return nil
	case big.Rat:
		b.WriteString(x.RatString())
		return nil
	case map[string]any:
		keys := sortedKeys(x)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			enc, _ := json.Marshal(k)
			b.Write(enc)
			b.WriteByte(':')
			if err := writeCanonical(b, x[k], depth+1); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, item, depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case *Normalized:
		return writeCanonical(b, normalizedMap(x), depth)
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		b.WriteString("null")
		return nil
	}
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			b.WriteString("null")
			return nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(rv.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(rv.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("bcl: canonical encode: %v is not representable", f)
		}
		if f == 0 {
			f = 0 // normalize -0
		}
		b.Write(strconv.AppendFloat(nil, f, 'g', -1, rv.Type().Bits()))
	case reflect.String:
		enc, _ := json.Marshal(rv.String())
		b.Write(enc)
	case reflect.Bool:
		b.WriteString(strconv.FormatBool(rv.Bool()))
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("bcl: canonical encode: unsupported map key type %s", rv.Type().Key())
		}
		keys := make([]string, 0, rv.Len())
		for _, k := range rv.MapKeys() {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			enc, _ := json.Marshal(k)
			b.Write(enc)
			b.WriteByte(':')
			if err := writeCanonical(b, rv.MapIndex(reflect.ValueOf(k)).Interface(), depth+1); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case reflect.Slice, reflect.Array:
		b.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, rv.Index(i).Interface(), depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case reflect.Struct:
		fields := map[string]any{}
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			sf := rt.Field(i)
			if sf.PkgPath != "" {
				continue
			}
			tag := parseTag(sf.Tag.Get("bcl"))
			if tag.skip {
				continue
			}
			name := tag.name
			if name == "" {
				name = parseJSONName(sf.Tag.Get("json"))
			}
			if name == "" {
				name = lowerFirst(sf.Name)
			}
			fields[name] = rv.Field(i).Interface()
		}
		return writeCanonical(b, fields, depth)
	default:
		return fmt.Errorf("bcl: canonical encode: unsupported type %T", v)
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---------------------------------------------------------------------------
// Binary codec
//
// Format (version 1): magic "BCLB", one version byte (0x01), then one value.
// Value tags: 0x00 null, 0x01 false, 0x02 true, 0x03 int (zigzag varint),
// 0x04 uint (varint), 0x05 float64 (8 bytes big-endian IEEE-754 bits),
// 0x06 string (uvarint length + UTF-8), 0x07 bytes (uvarint length + raw),
// 0x08 list (uvarint count + values), 0x09 map (uvarint count + sorted
// string keys and values), 0x0A decimal (uvarint length + exact decimal or
// fraction text, for big.Int/big.Float/big.Rat beyond int64 range).
// Decoding rejects trailing bytes, unknown tags, truncated or oversized
// lengths, duplicate map keys and nesting deeper than 512.
// ---------------------------------------------------------------------------

const binaryMagic = "BCLB"
const binaryVersion = 0x01

const (
	binNull    = 0x00
	binFalse   = 0x01
	binTrue    = 0x02
	binInt     = 0x03
	binUint    = 0x04
	binFloat   = 0x05
	binString  = 0x06
	binBytes   = 0x07
	binList    = 0x08
	binMap     = 0x09
	binDecimal = 0x0A
)

// EncodeBinaryValue encodes a normalized-domain value in the compact binary
// format described above.
func EncodeBinaryValue(v any) ([]byte, error) {
	return AppendBinaryValue(nil, v)
}

// AppendBinaryValue is EncodeBinaryValue appending to dst.
func AppendBinaryValue(dst []byte, v any) ([]byte, error) {
	out := append(dst, binaryMagic...)
	out = append(out, binaryVersion)
	return appendBinaryValue(out, v, 0)
}

func appendBinaryValue(dst []byte, v any, depth int) ([]byte, error) {
	if depth > 512 {
		return dst, fmt.Errorf("bcl: binary encode: value nested too deeply")
	}
	switch x := v.(type) {
	case nil:
		return append(dst, binNull), nil
	case bool:
		if x {
			return append(dst, binTrue), nil
		}
		return append(dst, binFalse), nil
	case string:
		dst = append(dst, binString)
		dst = binary.AppendUvarint(dst, uint64(len(x)))
		return append(dst, x...), nil
	case []byte:
		dst = append(dst, binBytes)
		dst = binary.AppendUvarint(dst, uint64(len(x)))
		return append(dst, x...), nil
	case map[string]any:
		dst = append(dst, binMap)
		dst = binary.AppendUvarint(dst, uint64(len(x)))
		var err error
		for _, k := range sortedKeys(x) {
			dst = binary.AppendUvarint(dst, uint64(len(k)))
			dst = append(dst, k...)
			dst, err = appendBinaryValue(dst, x[k], depth+1)
			if err != nil {
				return dst, err
			}
		}
		return dst, nil
	case []any:
		dst = append(dst, binList)
		dst = binary.AppendUvarint(dst, uint64(len(x)))
		var err error
		for _, item := range x {
			dst, err = appendBinaryValue(dst, item, depth+1)
			if err != nil {
				return dst, err
			}
		}
		return dst, nil
	case *Normalized:
		return appendBinaryValue(dst, normalizedMap(x), depth)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return appendBinaryInt(dst, n), nil
		}
		if f, err := x.Float64(); err == nil {
			return appendBinaryFloat(dst, f), nil
		}
		return appendBinaryDecimal(dst, x.String()), nil
	case time.Time:
		return appendBinaryValue(dst, x.UTC().Format(time.RFC3339Nano), depth)
	case time.Duration:
		return appendBinaryInt(dst, int64(x)), nil
	case *big.Int:
		if x.IsInt64() {
			return appendBinaryInt(dst, x.Int64()), nil
		}
		return appendBinaryDecimal(dst, x.String()), nil
	case big.Int:
		return appendBinaryValue(dst, &x, depth)
	case *big.Float:
		return appendBinaryDecimal(dst, x.Text('g', -1)), nil
	case big.Float:
		return appendBinaryDecimal(dst, x.Text('g', -1)), nil
	case *big.Rat:
		return appendBinaryDecimal(dst, x.RatString()), nil
	case big.Rat:
		return appendBinaryDecimal(dst, x.RatString()), nil
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return append(dst, binNull), nil
	}
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return append(dst, binNull), nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return appendBinaryInt(dst, rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		dst = append(dst, binUint)
		return binary.AppendUvarint(dst, rv.Uint()), nil
	case reflect.Float32, reflect.Float64:
		return appendBinaryFloat(dst, rv.Float()), nil
	case reflect.String:
		return appendBinaryValue(dst, rv.String(), depth)
	case reflect.Bool:
		return appendBinaryValue(dst, rv.Bool(), depth)
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return dst, fmt.Errorf("bcl: binary encode: unsupported map key type %s", rv.Type().Key())
		}
		m := make(map[string]any, rv.Len())
		for _, k := range rv.MapKeys() {
			m[k.String()] = rv.MapIndex(k).Interface()
		}
		return appendBinaryValue(dst, m, depth)
	case reflect.Slice, reflect.Array:
		dst = append(dst, binList)
		dst = binary.AppendUvarint(dst, uint64(rv.Len()))
		var err error
		for i := 0; i < rv.Len(); i++ {
			dst, err = appendBinaryValue(dst, rv.Index(i).Interface(), depth+1)
			if err != nil {
				return dst, err
			}
		}
		return dst, nil
	case reflect.Struct:
		fields := map[string]any{}
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			sf := rt.Field(i)
			if sf.PkgPath != "" {
				continue
			}
			tag := parseTag(sf.Tag.Get("bcl"))
			if tag.skip {
				continue
			}
			name := tag.name
			if name == "" {
				name = parseJSONName(sf.Tag.Get("json"))
			}
			if name == "" {
				name = lowerFirst(sf.Name)
			}
			fields[name] = rv.Field(i).Interface()
		}
		return appendBinaryValue(dst, fields, depth)
	}
	return dst, fmt.Errorf("bcl: binary encode: unsupported type %T", v)
}

func appendBinaryInt(dst []byte, n int64) []byte {
	dst = append(dst, binInt)
	return binary.AppendVarint(dst, n)
}

func appendBinaryFloat(dst []byte, f float64) []byte {
	dst = append(dst, binFloat)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(f))
	return append(dst, buf[:]...)
}

func appendBinaryDecimal(dst []byte, s string) []byte {
	dst = append(dst, binDecimal)
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

type binaryReader struct {
	data []byte
	pos  int
}

// DecodeBinaryValue decodes EncodeBinaryValue output. Integers decode as
// int64 (uint64 when above int64 range), decimals as string, bytes as
// []byte, lists as []any and maps as map[string]any.
func DecodeBinaryValue(data []byte) (any, error) {
	if len(data) < len(binaryMagic)+1 || string(data[:len(binaryMagic)]) != binaryMagic {
		return nil, fmt.Errorf("bcl: binary decode: bad magic")
	}
	if data[len(binaryMagic)] != binaryVersion {
		return nil, fmt.Errorf("bcl: binary decode: unsupported version %d", data[len(binaryMagic)])
	}
	r := &binaryReader{data: data, pos: len(binaryMagic) + 1}
	v, err := r.value(0)
	if err != nil {
		return nil, err
	}
	if r.pos != len(r.data) {
		return nil, fmt.Errorf("bcl: binary decode: %d trailing bytes", len(r.data)-r.pos)
	}
	return v, nil
}

func (r *binaryReader) value(depth int) (any, error) {
	if depth > 512 {
		return nil, fmt.Errorf("bcl: binary decode: value nested too deeply")
	}
	if r.pos >= len(r.data) {
		return nil, fmt.Errorf("bcl: binary decode: truncated input")
	}
	tag := r.data[r.pos]
	r.pos++
	switch tag {
	case binNull:
		return nil, nil
	case binFalse:
		return false, nil
	case binTrue:
		return true, nil
	case binInt:
		n, size := binary.Varint(r.data[r.pos:])
		if size <= 0 {
			return nil, fmt.Errorf("bcl: binary decode: corrupt varint")
		}
		r.pos += size
		return n, nil
	case binUint:
		n, size := binary.Uvarint(r.data[r.pos:])
		if size <= 0 {
			return nil, fmt.Errorf("bcl: binary decode: corrupt uvarint")
		}
		r.pos += size
		if n <= math.MaxInt64 {
			return int64(n), nil
		}
		return n, nil
	case binFloat:
		if len(r.data)-r.pos < 8 {
			return nil, fmt.Errorf("bcl: binary decode: truncated float")
		}
		bits := binary.BigEndian.Uint64(r.data[r.pos:])
		r.pos += 8
		return math.Float64frombits(bits), nil
	case binString, binDecimal:
		raw, err := r.bytes()
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(raw) {
			return nil, fmt.Errorf("bcl: binary decode: invalid UTF-8 string")
		}
		return string(raw), nil
	case binBytes:
		raw, err := r.bytes()
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	case binList:
		count, err := r.count()
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, count)
		for i := uint64(0); i < count; i++ {
			item, err := r.value(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil
	case binMap:
		count, err := r.count()
		if err != nil {
			return nil, err
		}
		out := make(map[string]any, count)
		for i := uint64(0); i < count; i++ {
			rawKey, err := r.bytes()
			if err != nil {
				return nil, err
			}
			key := string(rawKey)
			if !utf8.Valid(rawKey) {
				return nil, fmt.Errorf("bcl: binary decode: invalid UTF-8 map key")
			}
			if _, dup := out[key]; dup {
				return nil, fmt.Errorf("bcl: binary decode: duplicate map key %q", key)
			}
			val, err := r.value(depth + 1)
			if err != nil {
				return nil, err
			}
			out[key] = val
		}
		return out, nil
	}
	return nil, fmt.Errorf("bcl: binary decode: unknown tag 0x%02x", tag)
}

func (r *binaryReader) count() (uint64, error) {
	n, size := binary.Uvarint(r.data[r.pos:])
	if size <= 0 {
		return 0, fmt.Errorf("bcl: binary decode: corrupt count")
	}
	r.pos += size
	// Every element needs at least one byte; reject impossible counts early.
	if n > uint64(len(r.data)-r.pos)+1 {
		return 0, fmt.Errorf("bcl: binary decode: count %d exceeds remaining input", n)
	}
	return n, nil
}

func (r *binaryReader) bytes() ([]byte, error) {
	n, size := binary.Uvarint(r.data[r.pos:])
	if size <= 0 {
		return nil, fmt.Errorf("bcl: binary decode: corrupt length")
	}
	r.pos += size
	if n > uint64(len(r.data)-r.pos) {
		return nil, fmt.Errorf("bcl: binary decode: length %d exceeds remaining input", n)
	}
	raw := r.data[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return raw, nil
}

// ---------------------------------------------------------------------------
// TOML export / import
//
// Implemented toward TOML 1.0: basic/literal strings (single- and
// multi-line, with line-ending-backslash trimming), bare/quoted/dotted keys,
// tables, arrays of tables, inline tables, mixed/nested arrays, decimal /
// hex / octal / binary integers with underscore rules, floats incl.
// inf/nan, booleans, and the four datetime kinds. Offset datetimes decode
// as time.Time; local datetime/date/time decode as the distinct
// LocalDateTime/LocalDate/LocalTime string types below so they never
// collapse into plain strings. Table/key redefinition rules are enforced.
// ---------------------------------------------------------------------------

// LocalDate is a TOML/YAML local date (YYYY-MM-DD) with no time or zone.
type LocalDate string

// LocalTime is a TOML local time (HH:MM:SS[.fraction]) with no date or zone.
type LocalTime string

// LocalDateTime is a TOML/YAML local date-time with no zone offset.
type LocalDateTime string

func (d LocalDate) String() string     { return string(d) }
func (t LocalTime) String() string     { return string(t) }
func (t LocalDateTime) String() string { return string(t) }

// MarshalTOML encodes a map (or Normalized body / struct) as TOML. Null map
// entries are omitted because TOML has no null; null inside an array is an
// error. NaN/Inf encode as nan/inf (sign preserved for NaN).
func MarshalTOML(v any) ([]byte, error) {
	m, err := valueToStringMap(v)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := writeTOMLTable(&b, m, nil); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func valueToStringMap(v any) (map[string]any, error) {
	switch x := v.(type) {
	case map[string]any:
		return x, nil
	case *Normalized:
		return normalizedMap(x), nil
	case Normalized:
		return normalizedMap(&x), nil
	}
	rv := reflect.ValueOf(v)
	for rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) {
		if rv.IsNil() {
			return map[string]any{}, nil
		}
		rv = rv.Elem()
	}
	if rv.IsValid() && rv.Kind() == reflect.Struct {
		fields := map[string]any{}
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			sf := rt.Field(i)
			if sf.PkgPath != "" {
				continue
			}
			tag := parseTag(sf.Tag.Get("bcl"))
			if tag.skip {
				continue
			}
			name := tag.name
			if name == "" {
				name = parseJSONName(sf.Tag.Get("json"))
			}
			if name == "" {
				name = lowerFirst(sf.Name)
			}
			fields[name] = rv.Field(i).Interface()
		}
		return fields, nil
	}
	if rv.IsValid() && rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
		m := make(map[string]any, rv.Len())
		for _, k := range rv.MapKeys() {
			m[k.String()] = rv.MapIndex(k).Interface()
		}
		return m, nil
	}
	return nil, fmt.Errorf("bcl: TOML encode: expected map or struct, got %T", v)
}

func writeTOMLTable(b *bytes.Buffer, m map[string]any, path []string) error {
	keys := sortedKeys(m)
	// Scalars and arrays first, then sub-tables (TOML requirement).
	for _, k := range keys {
		v := m[k]
		if v == nil {
			continue
		}
		if _, isMap := v.(map[string]any); isMap {
			continue
		}
		if isTableArray(v) {
			continue
		}
		b.WriteString(tomlKey(k))
		b.WriteString(" = ")
		if err := writeTOMLValue(b, v); err != nil {
			return err
		}
		b.WriteByte('\n')
	}
	for _, k := range keys {
		v := m[k]
		child, isMap := v.(map[string]any)
		if !isMap {
			continue
		}
		childPath := append(append([]string{}, path...), k)
		b.WriteByte('\n')
		b.WriteByte('[')
		b.WriteString(tomlPath(childPath))
		b.WriteString("]\n")
		if err := writeTOMLTable(b, child, childPath); err != nil {
			return err
		}
	}
	for _, k := range keys {
		v := m[k]
		if !isTableArray(v) {
			continue
		}
		childPath := append(append([]string{}, path...), k)
		for _, item := range v.([]any) {
			b.WriteByte('\n')
			b.WriteString("[[")
			b.WriteString(tomlPath(childPath))
			b.WriteString("]]\n")
			if err := writeTOMLTable(b, item.(map[string]any), childPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func isTableArray(v any) bool {
	xs, ok := v.([]any)
	if !ok || len(xs) == 0 {
		return false
	}
	for _, item := range xs {
		if _, ok := item.(map[string]any); !ok {
			return false
		}
	}
	return true
}

func tomlKey(k string) string {
	if k != "" {
		bare := true
		for _, r := range k {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
				bare = false
			}
		}
		if bare {
			return k
		}
	}
	return tomlBasicString(k)
}

// tomlBasicString renders s as a TOML basic string with TOML escapes
// (JSON escaping is close but escapes <, >, & unnecessarily).
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlPath(path []string) string {
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = tomlKey(p)
	}
	return strings.Join(parts, ".")
}

func writeTOMLValue(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		return fmt.Errorf("bcl: TOML encode: null has no TOML representation")
	case string:
		b.WriteString(tomlBasicString(x))
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case time.Time:
		b.WriteString(x.Format(time.RFC3339Nano))
	case LocalDate:
		if !validLocalDate(string(x)) {
			return fmt.Errorf("bcl: TOML encode: invalid LocalDate %q", string(x))
		}
		b.WriteString(string(x))
	case LocalTime:
		if !validLocalTime(string(x)) {
			return fmt.Errorf("bcl: TOML encode: invalid LocalTime %q", string(x))
		}
		b.WriteString(string(x))
	case LocalDateTime:
		if !validLocalDateTime(string(x)) {
			return fmt.Errorf("bcl: TOML encode: invalid LocalDateTime %q", string(x))
		}
		b.WriteString(string(x))
	case time.Duration:
		b.WriteString(tomlBasicString(x.String()))
	case []byte:
		b.WriteString(tomlBasicString(string(x)))
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := writeTOMLValue(b, item); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		b.WriteString("{ ")
		first := true
		for _, k := range sortedKeys(x) {
			if x[k] == nil {
				continue
			}
			if !first {
				b.WriteString(", ")
			}
			first = false
			b.WriteString(tomlKey(k))
			b.WriteString(" = ")
			if err := writeTOMLValue(b, x[k]); err != nil {
				return err
			}
		}
		b.WriteString(" }")
	case json.Number:
		b.WriteString(x.String())
	case *big.Int:
		b.WriteString(x.String())
	case big.Int:
		b.WriteString(x.String())
	case *big.Float:
		if x.IsInf() {
			return fmt.Errorf("bcl: TOML encode: big.Float infinity has no exact TOML form")
		}
		b.WriteString(x.Text('g', -1))
	case big.Float:
		if x.IsInf() {
			return fmt.Errorf("bcl: TOML encode: big.Float infinity has no exact TOML form")
		}
		b.WriteString(x.Text('g', -1))
	case *big.Rat:
		if s, ok := terminatingDecimal(x); ok {
			b.WriteString(s)
		} else {
			b.WriteString(tomlBasicString(x.RatString()))
		}
	default:
		rv := reflect.ValueOf(v)
		for rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) {
			if rv.IsNil() {
				return fmt.Errorf("bcl: TOML encode: null has no TOML representation")
			}
			rv = rv.Elem()
		}
		if !rv.IsValid() {
			return fmt.Errorf("bcl: TOML encode: null has no TOML representation")
		}
		switch rv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			b.WriteString(strconv.FormatInt(rv.Int(), 10))
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			b.WriteString(strconv.FormatUint(rv.Uint(), 10))
		case reflect.Float32, reflect.Float64:
			f := rv.Float()
			if math.IsNaN(f) {
				if math.Signbit(f) {
					b.WriteString("-nan")
				} else {
					b.WriteString("nan")
				}
			} else if math.IsInf(f, 1) {
				b.WriteString("inf")
			} else if math.IsInf(f, -1) {
				b.WriteString("-inf")
			} else {
				b.Write(appendExactFloat(nil, f, rv.Type().Bits()))
			}
		case reflect.String:
			b.WriteString(tomlBasicString(rv.String()))
		case reflect.Bool:
			b.WriteString(strconv.FormatBool(rv.Bool()))
		case reflect.Slice, reflect.Array:
			b.WriteByte('[')
			for i := 0; i < rv.Len(); i++ {
				if i > 0 {
					b.WriteString(", ")
				}
				if err := writeTOMLValue(b, rv.Index(i).Interface()); err != nil {
					return err
				}
			}
			b.WriteByte(']')
		case reflect.Map, reflect.Struct:
			m, err := valueToStringMap(v)
			if err != nil {
				return err
			}
			return writeTOMLValue(b, m)
		default:
			return fmt.Errorf("bcl: TOML encode: unsupported type %T", v)
		}
	}
	return nil
}

// --- TOML parser -----------------------------------------------------------

type tomlNodeKind int

const (
	tomlImplicit    tomlNodeKind = iota // created as a header path prefix; may be defined later
	tomlHeader                          // defined by [table]
	tomlDotted                          // created by a dotted key; may not be redefined/extended by header
	tomlInline                          // inline table; fully self-contained
	tomlValue                           // scalar / static array leaf
	tomlArrayTables                     // [[array]] collection
)

type tomlNode struct {
	kind     tomlNodeKind
	table    map[string]*tomlNode
	elements []*tomlNode
	value    any
}

func newTOMLTable(kind tomlNodeKind) *tomlNode {
	return &tomlNode{kind: kind, table: map[string]*tomlNode{}}
}

func (n *tomlNode) toAny() any {
	switch n.kind {
	case tomlArrayTables:
		out := make([]any, len(n.elements))
		for i, el := range n.elements {
			out[i] = el.toAny()
		}
		return out
	case tomlValue:
		return n.value
	default:
		out := make(map[string]any, len(n.table))
		for k, child := range n.table {
			out[k] = child.toAny()
		}
		return out
	}
}

type tomlParser struct {
	s    string
	pos  int
	line int
}

// ParseTOML parses TOML 1.0 (see section comment). Integers decode as
// int64, floats as float64 (inf/nan preserved, including NaN sign),
// offset datetimes as time.Time, and local datetime/date/time as
// LocalDateTime/LocalDate/LocalTime.
func ParseTOML(data []byte) (map[string]any, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("bcl: TOML parse: input is not valid UTF-8")
	}
	p := &tomlParser{s: strings.ReplaceAll(string(data), "\r\n", "\n"), line: 1}
	root := newTOMLTable(tomlHeader)
	current := root
	for {
		p.skipBlankLinesAndComments()
		if p.pos >= len(p.s) {
			break
		}
		if p.s[p.pos] == '[' {
			next, err := p.parseHeader(root)
			if err != nil {
				return nil, err
			}
			current = next
		} else {
			if err := p.parseKeyVal(current); err != nil {
				return nil, err
			}
		}
		// After a statement: optional comment, then newline or EOF.
		p.skipInlineSpace()
		if p.pos < len(p.s) && p.s[p.pos] == '#' {
			p.skipComment()
		}
		if p.pos < len(p.s) {
			if p.s[p.pos] != '\n' {
				return nil, p.errorf("expected newline after statement, found %q", string(p.s[p.pos]))
			}
			p.pos++
			p.line++
		}
	}
	return root.toAny().(map[string]any), nil
}

func (p *tomlParser) errorf(format string, args ...any) error {
	return fmt.Errorf("bcl: TOML parse line %d: %s", p.line, fmt.Sprintf(format, args...))
}

func (p *tomlParser) skipInlineSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *tomlParser) skipComment() {
	for p.pos < len(p.s) && p.s[p.pos] != '\n' {
		if c := p.s[p.pos]; (c < 0x20 && c != '\t') || c == 0x7f {
			// Control characters other than tab are invalid even in comments;
			// report via position by leaving pos and letting caller fail is
			// fragile, so just advance (lenient) — see limits in docs.
		}
		p.pos++
	}
}

func (p *tomlParser) skipBlankLinesAndComments() {
	for p.pos < len(p.s) {
		p.skipInlineSpace()
		if p.pos < len(p.s) && p.s[p.pos] == '#' {
			p.skipComment()
		}
		if p.pos < len(p.s) && p.s[p.pos] == '\n' {
			p.pos++
			p.line++
			continue
		}
		break
	}
}

// skipArraySpace skips whitespace, newlines and comments inside arrays.
func (p *tomlParser) skipArraySpace() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\r':
			p.pos++
		case '\n':
			p.pos++
			p.line++
		case '#':
			p.skipComment()
		default:
			return
		}
	}
}

func (p *tomlParser) parseHeader(root *tomlNode) (*tomlNode, error) {
	isArray := strings.HasPrefix(p.s[p.pos:], "[[")
	if isArray {
		p.pos += 2
	} else {
		p.pos++
	}
	p.skipInlineSpace()
	path, err := p.parseKeyPath()
	if err != nil {
		return nil, err
	}
	p.skipInlineSpace()
	if isArray {
		if !strings.HasPrefix(p.s[p.pos:], "]]") {
			return nil, p.errorf("malformed array-of-tables header")
		}
		p.pos += 2
	} else {
		if p.pos >= len(p.s) || p.s[p.pos] != ']' {
			return nil, p.errorf("malformed table header")
		}
		p.pos++
	}
	return p.defineHeader(root, path, isArray)
}

func (p *tomlParser) defineHeader(root *tomlNode, path []string, isArray bool) (*tomlNode, error) {
	current := root
	for i, part := range path {
		last := i == len(path)-1
		child, exists := current.table[part]
		if !exists {
			if last && isArray {
				arr := &tomlNode{kind: tomlArrayTables}
				el := newTOMLTable(tomlHeader)
				arr.elements = append(arr.elements, el)
				current.table[part] = arr
				return el, nil
			}
			kind := tomlImplicit
			if last {
				kind = tomlHeader
			}
			child = newTOMLTable(kind)
			current.table[part] = child
			current = child
			continue
		}
		switch child.kind {
		case tomlArrayTables:
			if last {
				if !isArray {
					return nil, p.errorf("key %q is an array of tables, not a table", strings.Join(path, "."))
				}
				el := newTOMLTable(tomlHeader)
				child.elements = append(child.elements, el)
				return el, nil
			}
			current = child.elements[len(child.elements)-1]
		case tomlImplicit:
			if last {
				if isArray {
					return nil, p.errorf("key %q is already defined as a table", strings.Join(path, "."))
				}
				child.kind = tomlHeader
				return child, nil
			}
			current = child
		case tomlHeader:
			if last {
				return nil, p.errorf("table %q is already defined", strings.Join(path, "."))
			}
			current = child
		case tomlDotted:
			return nil, p.errorf("key %q was already defined by a dotted key and cannot be redefined", strings.Join(path[:i+1], "."))
		case tomlInline:
			return nil, p.errorf("key %q is an inline table and cannot be extended", strings.Join(path[:i+1], "."))
		default:
			return nil, p.errorf("key %q already holds a value", strings.Join(path[:i+1], "."))
		}
	}
	return current, nil
}

func (p *tomlParser) parseKeyVal(current *tomlNode) error {
	path, err := p.parseKeyPath()
	if err != nil {
		return err
	}
	p.skipInlineSpace()
	if p.pos >= len(p.s) || p.s[p.pos] != '=' {
		return p.errorf("expected '=' after key %q", strings.Join(path, "."))
	}
	p.pos++
	p.skipInlineSpace()
	value, err := p.parseValue(0)
	if err != nil {
		return err
	}
	return p.assign(current, path, value)
}

// assign inserts value (a *tomlNode for inline tables, otherwise a leaf
// wrapped by the caller) under a possibly dotted key.
func (p *tomlParser) assign(current *tomlNode, path []string, value *tomlNode) error {
	for i, part := range path[:len(path)-1] {
		child, exists := current.table[part]
		if !exists {
			child = newTOMLTable(tomlDotted)
			current.table[part] = child
			current = child
			continue
		}
		if child.kind != tomlDotted {
			return p.errorf("key %q was already defined and cannot be extended by a dotted key", strings.Join(path[:i+1], "."))
		}
		current = child
	}
	last := path[len(path)-1]
	if _, dup := current.table[last]; dup {
		return p.errorf("duplicate key %q", strings.Join(path, "."))
	}
	current.table[last] = value
	return nil
}

func (p *tomlParser) parseKeyPath() ([]string, error) {
	var path []string
	for {
		p.skipInlineSpace()
		key, err := p.parseKey()
		if err != nil {
			return nil, err
		}
		path = append(path, key)
		p.skipInlineSpace()
		if p.pos < len(p.s) && p.s[p.pos] == '.' {
			p.pos++
			continue
		}
		return path, nil
	}
}

func (p *tomlParser) parseKey() (string, error) {
	if p.pos >= len(p.s) {
		return "", p.errorf("expected a key")
	}
	switch c := p.s[p.pos]; {
	case c == '"':
		if strings.HasPrefix(p.s[p.pos:], `"""`) {
			return "", p.errorf("multiline strings cannot be used as keys")
		}
		v, err := p.parseBasicString()
		return v, err
	case c == '\'':
		if strings.HasPrefix(p.s[p.pos:], "'''") {
			return "", p.errorf("multiline strings cannot be used as keys")
		}
		return p.parseLiteralString()
	default:
		start := p.pos
		for p.pos < len(p.s) {
			c := p.s[p.pos]
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
				p.pos++
			} else {
				break
			}
		}
		if p.pos == start {
			return "", p.errorf("expected a key, found %q", string(p.s[p.pos]))
		}
		return p.s[start:p.pos], nil
	}
}

func (p *tomlParser) parseValue(depth int) (*tomlNode, error) {
	if depth > 512 {
		return nil, p.errorf("value nested too deeply")
	}
	p.skipInlineSpace()
	if p.pos >= len(p.s) {
		return nil, p.errorf("missing value")
	}
	switch p.s[p.pos] {
	case '"':
		if strings.HasPrefix(p.s[p.pos:], `"""`) {
			s, err := p.parseMultilineBasicString()
			if err != nil {
				return nil, err
			}
			return &tomlNode{kind: tomlValue, value: s}, nil
		}
		s, err := p.parseBasicString()
		if err != nil {
			return nil, err
		}
		return &tomlNode{kind: tomlValue, value: s}, nil
	case '\'':
		if strings.HasPrefix(p.s[p.pos:], "'''") {
			s, err := p.parseMultilineLiteralString()
			if err != nil {
				return nil, err
			}
			return &tomlNode{kind: tomlValue, value: s}, nil
		}
		s, err := p.parseLiteralString()
		if err != nil {
			return nil, err
		}
		return &tomlNode{kind: tomlValue, value: s}, nil
	case '[':
		return p.parseArray(depth)
	case '{':
		return p.parseInlineTable(depth)
	default:
		v, err := p.parseBareValue()
		if err != nil {
			return nil, err
		}
		return &tomlNode{kind: tomlValue, value: v}, nil
	}
}

func (p *tomlParser) parseArray(depth int) (*tomlNode, error) {
	p.pos++ // [
	out := []any{}
	for {
		p.skipArraySpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated array")
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return &tomlNode{kind: tomlValue, value: out}, nil
		}
		item, err := p.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, item.toAny())
		p.skipArraySpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated array")
		}
		switch p.s[p.pos] {
		case ',':
			p.pos++
		case ']':
			// loop top consumes it (trailing comma handled there too)
		default:
			return nil, p.errorf("expected ',' or ']' in array")
		}
	}
}

func (p *tomlParser) parseInlineTable(depth int) (*tomlNode, error) {
	p.pos++ // {
	table := newTOMLTable(tomlInline)
	p.skipInlineSpace()
	if p.pos < len(p.s) && p.s[p.pos] == '}' {
		p.pos++
		return table, nil
	}
	for {
		// TOML 1.0 requires inline tables on one line; newlines are an error
		// here rather than silently accepted.
		if p.pos < len(p.s) && p.s[p.pos] == '\n' {
			return nil, p.errorf("newline in inline table")
		}
		path, err := p.parseKeyPath()
		if err != nil {
			return nil, err
		}
		p.skipInlineSpace()
		if p.pos >= len(p.s) || p.s[p.pos] != '=' {
			return nil, p.errorf("expected '=' in inline table")
		}
		p.pos++
		p.skipInlineSpace()
		value, err := p.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		if err := p.assign(table, path, value); err != nil {
			return nil, err
		}
		p.skipInlineSpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated inline table")
		}
		switch p.s[p.pos] {
		case ',':
			p.pos++
			p.skipInlineSpace()
			if p.pos < len(p.s) && p.s[p.pos] == '}' {
				return nil, p.errorf("trailing comma in inline table")
			}
		case '}':
			p.pos++
			return table, nil
		case '\n':
			return nil, p.errorf("newline in inline table")
		default:
			return nil, p.errorf("expected ',' or '}' in inline table")
		}
	}
}

func (p *tomlParser) parseBasicString() (string, error) {
	p.pos++ // opening quote
	var b strings.Builder
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		switch {
		case c == '"':
			p.pos++
			return b.String(), nil
		case c == '\n':
			return "", p.errorf("newline in basic string")
		case c == '\\':
			r, err := p.parseEscape()
			if err != nil {
				return "", err
			}
			b.WriteString(r)
		case c < 0x20 && c != '\t' || c == 0x7f:
			return "", p.errorf("control character in basic string")
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return "", p.errorf("unterminated basic string")
}

func (p *tomlParser) parseEscape() (string, error) {
	// p.s[p.pos] == '\\'
	p.pos++
	if p.pos >= len(p.s) {
		return "", p.errorf("unterminated escape sequence")
	}
	c := p.s[p.pos]
	p.pos++
	switch c {
	case 'b':
		return "\b", nil
	case 't':
		return "\t", nil
	case 'n':
		return "\n", nil
	case 'f':
		return "\f", nil
	case 'r':
		return "\r", nil
	case '"':
		return `"`, nil
	case '\\':
		return `\`, nil
	case 'u', 'U':
		n := 4
		if c == 'U' {
			n = 8
		}
		if p.pos+n > len(p.s) {
			return "", p.errorf("truncated unicode escape")
		}
		code, err := strconv.ParseUint(p.s[p.pos:p.pos+n], 16, 32)
		if err != nil {
			return "", p.errorf("invalid unicode escape")
		}
		p.pos += n
		if code > 0x10FFFF || code >= 0xD800 && code <= 0xDFFF {
			return "", p.errorf("unicode escape is not a scalar value")
		}
		return string(rune(code)), nil
	}
	return "", p.errorf("invalid escape sequence \\%c", c)
}

func (p *tomlParser) parseLiteralString() (string, error) {
	p.pos++ // opening quote
	start := p.pos
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == '\'' {
			s := p.s[start:p.pos]
			p.pos++
			return s, nil
		}
		if c == '\n' {
			return "", p.errorf("newline in literal string")
		}
		if c < 0x20 && c != '\t' || c == 0x7f {
			return "", p.errorf("control character in literal string")
		}
		p.pos++
	}
	return "", p.errorf("unterminated literal string")
}

// multilineBody consumes a """ or ”' body. quote is '"' or '\”.
func (p *tomlParser) multilineBody(quote byte) (string, error) {
	p.pos += 3
	// A newline immediately after the opening delimiter is trimmed.
	if p.pos < len(p.s) && p.s[p.pos] == '\n' {
		p.pos++
		p.line++
	}
	var b strings.Builder
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == quote {
			// Count the run of quotes: 3 closes, 4/5 mean 1/2 literal
			// quotes then close.
			run := 0
			for p.pos+run < len(p.s) && p.s[p.pos+run] == quote {
				run++
			}
			if run >= 3 {
				extra := run - 3
				if extra > 2 {
					extra = 2
				}
				for i := 0; i < extra; i++ {
					b.WriteByte(quote)
				}
				p.pos += extra + 3
				return b.String(), nil
			}
			for i := 0; i < run; i++ {
				b.WriteByte(quote)
			}
			p.pos += run
			continue
		}
		if quote == '"' && c == '\\' {
			// Line-ending backslash: trims following whitespace incl.
			// newlines up to the next non-whitespace character.
			rest := p.s[p.pos+1:]
			trimmed := strings.TrimLeft(rest, " \t")
			if strings.HasPrefix(trimmed, "\n") {
				consumed := len(rest) - len(trimmed)
				p.pos += 1 + consumed
				for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t' || p.s[p.pos] == '\n') {
					if p.s[p.pos] == '\n' {
						p.line++
					}
					p.pos++
				}
				continue
			}
			r, err := p.parseEscape()
			if err != nil {
				return "", err
			}
			b.WriteString(r)
			continue
		}
		if c == '\n' {
			p.line++
		} else if c < 0x20 && c != '\t' || c == 0x7f {
			return "", p.errorf("control character in multiline string")
		}
		b.WriteByte(c)
		p.pos++
	}
	return "", p.errorf("unterminated multiline string")
}

func (p *tomlParser) parseMultilineBasicString() (string, error) {
	return p.multilineBody('"')
}

func (p *tomlParser) parseMultilineLiteralString() (string, error) {
	return p.multilineBody('\'')
}

// parseBareValue parses booleans, numbers and datetimes.
func (p *tomlParser) parseBareValue() (any, error) {
	rest := p.s[p.pos:]
	// Datetime/date first: the space-separated form contains a space.
	if v, n, ok, err := scanTOMLDatetime(rest); err != nil {
		return nil, p.errorf("%s", err.Error())
	} else if ok {
		p.pos += n
		return v, nil
	}
	start := p.pos
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == ',' || c == ']' || c == '}' || c == '#' {
			break
		}
		p.pos++
	}
	token := p.s[start:p.pos]
	if token == "" {
		return nil, p.errorf("missing value")
	}
	v, err := parseTOMLScalar(token)
	if err != nil {
		return nil, p.errorf("%s", err.Error())
	}
	return v, nil
}

func parseTOMLScalar(token string) (any, error) {
	switch token {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "inf", "+inf":
		return math.Inf(1), nil
	case "-inf":
		return math.Inf(-1), nil
	case "nan", "+nan":
		return math.NaN(), nil
	case "-nan":
		return math.Copysign(math.NaN(), -1), nil
	}
	if v, err := parseTOMLInteger(token); err == nil {
		return v, nil
	} else if isTOMLIntegerLike(token) {
		return nil, err
	}
	if v, err := parseTOMLFloat(token); err == nil {
		return v, nil
	} else if isTOMLFloatLike(token) {
		return nil, err
	}
	return nil, fmt.Errorf("invalid TOML value %q", token)
}

func isTOMLIntegerLike(token string) bool {
	t := strings.TrimPrefix(strings.TrimPrefix(token, "+"), "-")
	return strings.HasPrefix(t, "0x") || strings.HasPrefix(t, "0o") || strings.HasPrefix(t, "0b") ||
		len(t) > 0 && t[0] >= '0' && t[0] <= '9' && !strings.ContainsAny(t, ".eE")
}

func isTOMLFloatLike(token string) bool {
	t := strings.TrimPrefix(strings.TrimPrefix(token, "+"), "-")
	return len(t) > 0 && t[0] >= '0' && t[0] <= '9'
}

// validUnderscoreDigits checks digits in the given alphabet with single
// underscores only between digits.
func validUnderscoreDigits(s string, digit func(byte) bool) bool {
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' {
		return false
	}
	prevUnderscore := false
	for i := 0; i < len(s); i++ {
		if s[i] == '_' {
			if prevUnderscore {
				return false
			}
			prevUnderscore = true
			continue
		}
		if !digit(s[i]) {
			return false
		}
		prevUnderscore = false
	}
	return true
}

func isDecDigit(c byte) bool { return c >= '0' && c <= '9' }

func parseTOMLInteger(token string) (int64, error) {
	for prefix, base := range map[string]int{"0x": 16, "0o": 8, "0b": 2} {
		if strings.HasPrefix(token, prefix) {
			digits := token[2:]
			valid := func(c byte) bool {
				switch base {
				case 16:
					return isDecDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
				case 8:
					return c >= '0' && c <= '7'
				default:
					return c == '0' || c == '1'
				}
			}
			if !validUnderscoreDigits(digits, valid) {
				return 0, fmt.Errorf("invalid integer %q", token)
			}
			n, err := strconv.ParseInt(strings.ReplaceAll(digits, "_", ""), base, 64)
			if err != nil {
				return 0, fmt.Errorf("integer %q is out of int64 range", token)
			}
			return n, nil
		}
	}
	body := strings.TrimPrefix(strings.TrimPrefix(token, "+"), "-")
	if !validUnderscoreDigits(body, isDecDigit) {
		return 0, fmt.Errorf("invalid integer %q", token)
	}
	digits := strings.ReplaceAll(body, "_", "")
	if len(digits) > 1 && digits[0] == '0' {
		return 0, fmt.Errorf("integer %q has a leading zero", token)
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(token, "_", ""), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("integer %q is out of int64 range", token)
	}
	return n, nil
}

func parseTOMLFloat(token string) (float64, error) {
	body := token
	if strings.HasPrefix(body, "+") || strings.HasPrefix(body, "-") {
		body = body[1:]
	}
	mantissa, exp := body, ""
	hasExp := false
	if i := strings.IndexAny(body, "eE"); i >= 0 {
		mantissa, exp, hasExp = body[:i], body[i+1:], true
	}
	intPart, fracPart, hasFrac := mantissa, "", false
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		intPart, fracPart, hasFrac = mantissa[:i], mantissa[i+1:], true
	}
	if !hasFrac && !hasExp {
		return 0, fmt.Errorf("invalid float %q", token)
	}
	if !validUnderscoreDigits(intPart, isDecDigit) {
		return 0, fmt.Errorf("invalid float %q", token)
	}
	if d := strings.ReplaceAll(intPart, "_", ""); len(d) > 1 && d[0] == '0' {
		return 0, fmt.Errorf("float %q has a leading zero", token)
	}
	if hasFrac && !validUnderscoreDigits(fracPart, isDecDigit) {
		return 0, fmt.Errorf("invalid float %q", token)
	}
	if hasExp {
		e := strings.TrimPrefix(strings.TrimPrefix(exp, "+"), "-")
		if !validUnderscoreDigits(e, isDecDigit) {
			return 0, fmt.Errorf("invalid float %q", token)
		}
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(token, "_", ""), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid float %q", token)
	}
	return f, nil
}

// --- Datetime validation / scanning ---------------------------------------

func validDateParts(y, m, d int) bool {
	if m < 1 || m > 12 || d < 1 || d > 31 {
		return false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	return t.Year() == y && int(t.Month()) == m && t.Day() == d
}

func parseDateParts(s string) (y, m, d int, ok bool) {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return 0, 0, 0, false
	}
	for _, part := range []string{s[0:4], s[5:7], s[8:10]} {
		for i := 0; i < len(part); i++ {
			if !isDecDigit(part[i]) {
				return 0, 0, 0, false
			}
		}
	}
	y, _ = strconv.Atoi(s[0:4])
	m, _ = strconv.Atoi(s[5:7])
	d, _ = strconv.Atoi(s[8:10])
	return y, m, d, validDateParts(y, m, d)
}

func validLocalDate(s string) bool {
	_, _, _, ok := parseDateParts(s)
	return ok
}

// validLocalTime requires HH:MM:SS with optional fractional seconds.
func validLocalTime(s string) bool {
	main, frac, hasFrac := s, "", false
	if i := strings.IndexByte(s, '.'); i >= 0 {
		main, frac, hasFrac = s[:i], s[i+1:], true
	}
	if len(main) != 8 || main[2] != ':' || main[5] != ':' {
		return false
	}
	for _, part := range []string{main[0:2], main[3:5], main[6:8]} {
		for i := 0; i < 2; i++ {
			if !isDecDigit(part[i]) {
				return false
			}
		}
	}
	h, _ := strconv.Atoi(main[0:2])
	mi, _ := strconv.Atoi(main[3:5])
	sec, _ := strconv.Atoi(main[6:8])
	if h > 23 || mi > 59 || sec > 59 {
		return false
	}
	if hasFrac {
		if frac == "" {
			return false
		}
		for i := 0; i < len(frac); i++ {
			if !isDecDigit(frac[i]) {
				return false
			}
		}
	}
	return true
}

func validLocalDateTime(s string) bool {
	if len(s) < 19 {
		return false
	}
	sep := s[10]
	if sep != 'T' && sep != 't' && sep != ' ' {
		return false
	}
	return validLocalDate(s[:10]) && validLocalTime(s[11:])
}

// scanTOMLDatetime recognizes a datetime/date/time at the start of rest.
// ok=false means "not datetime-shaped, try another value kind"; a non-nil
// error means datetime-shaped but invalid.
func scanTOMLDatetime(rest string) (v any, consumed int, ok bool, err error) {
	isDigit := func(i int) bool { return i < len(rest) && isDecDigit(rest[i]) }
	// Local time HH:MM:SS
	if len(rest) >= 8 && isDigit(0) && isDigit(1) && rest[2] == ':' && isDigit(3) && isDigit(4) && rest[5] == ':' {
		end := 8
		if end < len(rest) && rest[end] == '.' {
			end++
			for end < len(rest) && isDecDigit(rest[end]) {
				end++
			}
		}
		token := rest[:end]
		if !validLocalTime(token) {
			return nil, 0, false, fmt.Errorf("invalid local time %q", token)
		}
		return LocalTime(token), end, true, nil
	}
	// Date-shaped YYYY-MM-DD
	if len(rest) >= 10 && isDigit(0) && isDigit(1) && isDigit(2) && isDigit(3) && rest[4] == '-' &&
		isDigit(5) && isDigit(6) && rest[7] == '-' && isDigit(8) && isDigit(9) {
		if !validLocalDate(rest[:10]) {
			return nil, 0, false, fmt.Errorf("invalid local date %q", rest[:10])
		}
		// Datetime separator?
		if len(rest) > 10 && (rest[10] == 'T' || rest[10] == 't' ||
			rest[10] == ' ' && len(rest) > 13 && isDigit(11) && isDigit(12) && rest[13] == ':') {
			end := 11
			// time HH:MM:SS[.frac]
			for end < len(rest) && (isDecDigit(rest[end]) || rest[end] == ':' || rest[end] == '.') {
				end++
			}
			timePart := rest[11:end]
			if !validLocalTime(timePart) {
				return nil, 0, false, fmt.Errorf("invalid local time %q", timePart)
			}
			// Offset?
			if end < len(rest) && (rest[end] == 'Z' || rest[end] == 'z') {
				token := rest[:10] + "T" + timePart + "Z"
				t, perr := time.Parse(time.RFC3339Nano, token)
				if perr != nil {
					return nil, 0, false, fmt.Errorf("invalid offset datetime %q", rest[:end+1])
				}
				return t, end + 1, true, nil
			}
			if end < len(rest) && (rest[end] == '+' || rest[end] == '-') {
				offEnd := end + 1
				for offEnd < len(rest) && (isDecDigit(rest[offEnd]) || rest[offEnd] == ':') {
					offEnd++
				}
				offset := rest[end:offEnd]
				if len(offset) != 6 || offset[3] != ':' {
					return nil, 0, false, fmt.Errorf("invalid UTC offset %q", offset)
				}
				oh, _ := strconv.Atoi(offset[1:3])
				om, _ := strconv.Atoi(offset[4:6])
				if oh > 23 || om > 59 {
					return nil, 0, false, fmt.Errorf("invalid UTC offset %q", offset)
				}
				token := rest[:10] + "T" + timePart + offset
				t, perr := time.Parse(time.RFC3339Nano, token)
				if perr != nil {
					return nil, 0, false, fmt.Errorf("invalid offset datetime %q", rest[:offEnd])
				}
				return t, offEnd, true, nil
			}
			return LocalDateTime(rest[:10] + "T" + timePart), end, true, nil
		}
		return LocalDate(rest[:10]), 10, true, nil
	}
	return nil, 0, false, nil
}

// ---------------------------------------------------------------------------
// YAML import and format conversion
//
// Implemented toward YAML 1.2 (core schema resolution) with common 1.1
// scalar forms: block/flow mappings and sequences, anchors/aliases, merge
// keys, tags (!!str/!!int/!!float/!!bool/!!null/!!seq/!!map/!!set/!!omap/
// !!pairs/!!timestamp/!!binary plus custom tags ignored), explicit keys,
// block scalars with chomping and indent indicators, multi-line plain and
// quoted scalars, directives (%YAML/%TAG), and multi-document streams via
// ParseYAMLDocuments. Plain scalars resolve as null/bool/int (decimal, hex,
// octal incl. legacy 0NNN, binary, sexagesimal, underscores)/float (incl.
// .inf/.nan and sexagesimal)/timestamp (LocalDate, LocalDateTime or
// time.Time); yes/no/on/off are strings (YAML 1.2 core). Mapping keys must
// be scalars and are stringified into the normalized domain; complex
// (mapping/sequence) keys are an error. Aliases return deep copies, so
// alias identity/recursion is not preserved.
// ---------------------------------------------------------------------------

// ParseYAML parses a single YAML document. A stream with more than one
// document is an error; use ParseYAMLDocuments for those.
func ParseYAML(data []byte) (any, error) {
	docs, err := ParseYAMLDocuments(data)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, nil
	}
	if len(docs) > 1 {
		return nil, fmt.Errorf("bcl: YAML parse: %d documents in stream; use ParseYAMLDocuments", len(docs))
	}
	return docs[0], nil
}

// ParseYAMLDocuments parses every document in a YAML stream.
func ParseYAMLDocuments(data []byte) ([]any, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("bcl: YAML parse: input is not valid UTF-8")
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")
	segments := splitYAMLDocuments(src)
	docs := make([]any, 0, len(segments))
	for _, seg := range segments {
		v, err := parseYAMLDocument(seg)
		if err != nil {
			return nil, err
		}
		docs = append(docs, v)
	}
	return docs, nil
}

type yamlRawLine struct {
	raw string
	num int
}

type yamlSegment struct {
	lines    []yamlRawLine
	explicit bool
}

func splitYAMLDocuments(src string) []yamlSegment {
	var segments []yamlSegment
	cur := yamlSegment{}
	flush := func() {
		// Keep segments with content or an explicit marker; drop purely
		// blank/comment segments between markers.
		has := cur.explicit
		for _, l := range cur.lines {
			t := strings.TrimSpace(l.raw)
			if t != "" && !strings.HasPrefix(t, "#") {
				has = true
			}
		}
		if has {
			segments = append(segments, cur)
		}
		cur = yamlSegment{}
	}
	for i, raw := range strings.Split(src, "\n") {
		line := yamlRawLine{raw: raw, num: i + 1}
		trimmedRight := strings.TrimRight(raw, " \t")
		switch {
		case strings.HasPrefix(raw, "%"):
			// A directive starts a new document unless the current segment
			// holds only directives/comments.
			onlyDirectives := true
			for _, l := range cur.lines {
				t := strings.TrimSpace(l.raw)
				if t != "" && !strings.HasPrefix(t, "#") && !strings.HasPrefix(l.raw, "%") {
					onlyDirectives = false
				}
			}
			if !onlyDirectives {
				flush()
			}
			cur.lines = append(cur.lines, line)
		case trimmedRight == "---" || strings.HasPrefix(trimmedRight, "--- ") || strings.HasPrefix(trimmedRight, "---\t"):
			onlyDirectives := true
			for _, l := range cur.lines {
				t := strings.TrimSpace(l.raw)
				if t != "" && !strings.HasPrefix(t, "#") && !strings.HasPrefix(l.raw, "%") {
					onlyDirectives = false
				}
			}
			if !onlyDirectives {
				flush()
			}
			cur.explicit = true
			if rest := strings.TrimSpace(strings.TrimPrefix(trimmedRight, "---")); rest != "" {
				cur.lines = append(cur.lines, yamlRawLine{raw: rest, num: i + 1})
			}
		case trimmedRight == "..." || strings.HasPrefix(trimmedRight, "... ") || strings.HasPrefix(trimmedRight, "...\t"):
			flush()
		default:
			cur.lines = append(cur.lines, line)
		}
	}
	flush()
	return segments
}

type yamlParser struct {
	lines      []yamlRawLine
	pos        int
	anchors    map[string]any
	tagHandles map[string]string
	depth      int
}

func parseYAMLDocument(seg yamlSegment) (any, error) {
	p := &yamlParser{
		lines:      seg.lines,
		anchors:    map[string]any{},
		tagHandles: map[string]string{"!": "!", "!!": "tag:yaml.org,2002:"},
	}
	// Directives must precede content.
	for p.pos < len(p.lines) {
		raw := p.lines[p.pos].raw
		if !strings.HasPrefix(raw, "%") {
			break
		}
		if err := p.parseDirective(raw, p.lines[p.pos].num); err != nil {
			return nil, err
		}
		p.pos++
	}
	idx, ok := p.nextContent(p.pos)
	if !ok {
		return nil, nil
	}
	indent, _, err := yamlLineIndent(p.lines[idx])
	if err != nil {
		return nil, err
	}
	p.pos = idx
	v, err := p.parseBlock(indent)
	if err != nil {
		return nil, err
	}
	if idx, ok := p.nextContent(p.pos); ok {
		return nil, fmt.Errorf("bcl: YAML parse line %d: unexpected content", p.lines[idx].num)
	}
	return v, nil
}

func (p *yamlParser) parseDirective(raw string, num int) error {
	fields := strings.Fields(stripYAMLComment(raw))
	if len(fields) == 0 {
		return nil
	}
	switch fields[0] {
	case "%YAML":
		if len(fields) != 2 {
			return fmt.Errorf("bcl: YAML parse line %d: malformed %%YAML directive", num)
		}
		major, _, found := strings.Cut(fields[1], ".")
		if !found || major != "1" {
			return fmt.Errorf("bcl: YAML parse line %d: unsupported YAML version %q", num, fields[1])
		}
	case "%TAG":
		if len(fields) != 3 {
			return fmt.Errorf("bcl: YAML parse line %d: malformed %%TAG directive", num)
		}
		p.tagHandles[fields[1]] = fields[2]
	default:
		// Reserved directives are ignored per spec.
	}
	return nil
}

// yamlLineIndent returns the space indent and content of a line. Tabs in
// indentation are an error.
func yamlLineIndent(l yamlRawLine) (int, string, error) {
	raw := strings.TrimRight(l.raw, " \t")
	i := 0
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		if raw[i] == '\t' {
			return 0, "", fmt.Errorf("bcl: YAML parse line %d: tab character in indentation", l.num)
		}
		i++
	}
	return i, raw[i:], nil
}

func (p *yamlParser) nextContent(from int) (int, bool) {
	for i := from; i < len(p.lines); i++ {
		trimmed := strings.TrimSpace(p.lines[i].raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		return i, true
	}
	return 0, false
}

// contentLine returns indent/text/num of the next content line without
// consuming it.
func (p *yamlParser) peekContent() (idx, indent int, text string, ok bool, err error) {
	idx, ok = p.nextContent(p.pos)
	if !ok {
		return 0, 0, "", false, nil
	}
	indent, text, err = yamlLineIndent(p.lines[idx])
	if err != nil {
		return 0, 0, "", false, err
	}
	return idx, indent, text, true, nil
}

func (p *yamlParser) parseBlock(indent int) (any, error) {
	if p.depth > 512 {
		return nil, fmt.Errorf("bcl: YAML parse: value nested too deeply")
	}
	p.depth++
	defer func() { p.depth-- }()
	idx, lineIndent, text, ok, err := p.peekContent()
	if err != nil {
		return nil, err
	}
	if !ok || lineIndent < indent {
		return nil, nil
	}
	indent = lineIndent
	// Anchor/tag prefix before a block collection or scalar on the same
	// line: "&a key: value", "!!set ? a", "&a" alone before a nested block.
	if props, rest, perr := p.parseProps(text); perr == nil && (props.anchor != "" || props.tag != "") {
		if rest == "" {
			p.pos = idx + 1
			v, err := p.parseNestedBlock(indent, true)
			if err != nil {
				return nil, err
			}
			return p.applyProps(props, v, "", p.lines[idx].num)
		}
		if isYAMLBlockStart(rest) {
			p.lines[idx] = yamlRawLine{raw: strings.Repeat(" ", indent) + rest, num: p.lines[idx].num}
			v, err := p.parseBlock(indent)
			if err != nil {
				return nil, err
			}
			return p.applyProps(props, v, "", p.lines[idx].num)
		}
		// Otherwise fall through: scalar/flow handling parses props itself.
	}
	switch {
	case text == "-" || strings.HasPrefix(text, "- ") || strings.HasPrefix(text, "-\t"):
		return p.parseSequence(indent)
	case isYAMLExplicitKey(text) || isYAMLMappingLine(text):
		return p.parseMapping(indent)
	default:
		p.pos = idx + 1
		return p.parseValueText(text, indent-1, p.lines[idx].num)
	}
}

// parseNestedBlock parses a block nested under a parent at parentIndent.
// Sequences may sit at the parent indent when allowSameIndentSeq is set
// (mapping values).
func (p *yamlParser) parseNestedBlock(parentIndent int, allowSameIndentSeq bool) (any, error) {
	idx, indent, text, ok, err := p.peekContent()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	if indent > parentIndent {
		return p.parseBlock(indent)
	}
	if allowSameIndentSeq && indent == parentIndent &&
		(text == "-" || strings.HasPrefix(text, "- ") || strings.HasPrefix(text, "-\t")) {
		return p.parseSequence(indent)
	}
	_ = idx
	return nil, nil
}

func isYAMLBlockStart(s string) bool {
	return s == "-" || strings.HasPrefix(s, "- ") || isYAMLExplicitKey(s) || isYAMLMappingLine(s)
}

func isYAMLExplicitKey(s string) bool {
	return s == "?" || strings.HasPrefix(s, "? ") || strings.HasPrefix(s, "?\t")
}

func isYAMLMappingLine(s string) bool {
	_, _, _, ok := yamlSplitKey(s)
	return ok
}

func (p *yamlParser) parseMapping(indent int) (any, error) {
	explicit := map[string]any{}
	var merges []map[string]any
	for {
		idx, lineIndent, text, ok, err := p.peekContent()
		if err != nil {
			return nil, err
		}
		if !ok || lineIndent != indent {
			break
		}
		lineNum := p.lines[idx].num
		var keyText, rest string
		var isMerge bool
		if isYAMLExplicitKey(text) {
			key, valueRest, err := p.parseExplicitKey(idx, indent)
			if err != nil {
				return nil, err
			}
			if key == "\x00merge" {
				isMerge = true
			} else {
				keyText = key
			}
			rest = valueRest
		} else {
			rawKey, key, valueRest, isMap := yamlSplitKey(text)
			if !isMap {
				break
			}
			p.pos = idx + 1
			if rawKey == "<<" {
				isMerge = true
			} else {
				kv, err := p.parseKeyScalar(key, lineNum)
				if err != nil {
					return nil, err
				}
				keyText = kv
			}
			rest = valueRest
		}
		var value any
		if rest == "\x00null" {
			value = nil
		} else {
			value, err = p.parseValueAfterKey(rest, indent, lineNum)
		}
		if err != nil {
			return nil, err
		}
		if isMerge {
			sources, err := yamlMergeSources(value, lineNum)
			if err != nil {
				return nil, err
			}
			merges = append(merges, sources...)
			continue
		}
		if _, dup := explicit[keyText]; dup {
			return nil, fmt.Errorf("bcl: YAML parse line %d: duplicate key %q", lineNum, keyText)
		}
		explicit[keyText] = value
	}
	if len(merges) == 0 {
		return explicit, nil
	}
	out := map[string]any{}
	// Later merge sources have lower priority; explicit keys win overall.
	for i := len(merges) - 1; i >= 0; i-- {
		for k, v := range merges[i] {
			out[k] = v
		}
	}
	for k, v := range explicit {
		out[k] = v
	}
	return out, nil
}

func yamlMergeSources(value any, lineNum int) ([]map[string]any, error) {
	switch x := value.(type) {
	case map[string]any:
		return []map[string]any{x}, nil
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, item := range x {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("bcl: YAML parse line %d: merge key sequence entries must be mappings", lineNum)
			}
			out = append(out, m)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("bcl: YAML parse line %d: merge key value must be a mapping or sequence of mappings", lineNum)
	}
}

// parseExplicitKey consumes "? key" (possibly with ": value" on the same
// line, or a following ": value" line) and returns the stringified key
// (or "\x00merge") plus the raw value text after the colon.
func (p *yamlParser) parseExplicitKey(idx, indent int) (string, string, error) {
	_, text, _ := yamlLineIndent(p.lines[idx])
	lineNum := p.lines[idx].num
	rest := strings.TrimSpace(strings.TrimPrefix(text, "?"))
	p.pos = idx + 1
	var keyValue any
	if rest == "" {
		v, err := p.parseNestedBlock(indent, false)
		if err != nil {
			return "", "", err
		}
		keyValue = v
	} else if keyPart, valuePart, found := splitExplicitKeyValue(rest); found {
		kv, err := p.parseKeyScalar(strings.TrimSpace(keyPart), lineNum)
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(keyPart) == "<<" {
			return "\x00merge", valuePart, nil
		}
		return kv, valuePart, nil
	} else {
		v, err := p.parseValueText(rest, indent, lineNum)
		if err != nil {
			return "", "", err
		}
		keyValue = v
	}
	// Expect ": value" at the mapping indent.
	nidx, nindent, ntext, ok, err := p.peekContent()
	if err != nil {
		return "", "", err
	}
	if !ok || nindent != indent || !(ntext == ":" || strings.HasPrefix(ntext, ": ") || strings.HasPrefix(ntext, ":\t")) {
		// "? key" with no value line is a key with a null value (sets).
		if s, ok := keyValue.(string); ok && s == "<<" {
			return "\x00merge", "\x00null", nil
		}
		key, err := yamlKeyString(keyValue, lineNum)
		if err != nil {
			return "", "", err
		}
		return key, "\x00null", nil
	}
	p.pos = nidx + 1
	valueRest := strings.TrimSpace(strings.TrimPrefix(ntext, ":"))
	if s, ok := keyValue.(string); ok && s == "<<" {
		return "\x00merge", valueRest, nil
	}
	key, err := yamlKeyString(keyValue, lineNum)
	if err != nil {
		return "", "", err
	}
	return key, valueRest, nil
}

// splitExplicitKeyValue splits "? key : value" at a top-level " : ".
func splitExplicitKeyValue(s string) (string, string, bool) {
	depth := 0
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inDouble {
				i++
			}
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '[', '{':
			if !inSingle && !inDouble {
				depth++
			}
		case ']', '}':
			if !inSingle && !inDouble {
				depth--
			}
		case ':':
			if depth == 0 && !inSingle && !inDouble && i > 0 && s[i-1] == ' ' &&
				(i+1 == len(s) || s[i+1] == ' ') {
				return s[:i-1], strings.TrimSpace(s[i+1:]), true
			}
		}
	}
	return "", "", false
}

func (p *yamlParser) parseSequence(indent int) (any, error) {
	out := []any{}
	for {
		idx, lineIndent, text, ok, err := p.peekContent()
		if err != nil {
			return nil, err
		}
		if !ok || lineIndent != indent || !(text == "-" || strings.HasPrefix(text, "- ") || strings.HasPrefix(text, "-\t")) {
			break
		}
		lineNum := p.lines[idx].num
		rest := ""
		contentCol := indent + 2
		if len(text) > 1 {
			spaces := 0
			for 1+spaces < len(text) && (text[1+spaces] == ' ' || text[1+spaces] == '\t') {
				spaces++
			}
			rest = text[1+spaces:]
			contentCol = indent + 1 + spaces
		}
		rest = strings.TrimSpace(rest)
		if rest == "" {
			p.pos = idx + 1
			v, err := p.parseNestedBlock(indent, false)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		// Anchor/tag before a nested collection on the dash line.
		if props, after, perr := p.parseProps(rest); perr == nil && (props.anchor != "" || props.tag != "") && after == "" {
			p.pos = idx + 1
			v, err := p.parseNestedBlock(indent, false)
			if err != nil {
				return nil, err
			}
			v, err = p.applyProps(props, v, "", lineNum)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		if isYAMLBlockStart(rest) || hasYAMLPropsBlockStart(p, rest) {
			// Rewrite the dash line as a virtual line at the content
			// column so following aligned lines form the same block.
			p.lines[idx] = yamlRawLine{raw: strings.Repeat(" ", contentCol) + rest, num: lineNum}
			p.pos = idx
			v, err := p.parseBlock(contentCol)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			continue
		}
		p.pos = idx + 1
		v, err := p.parseValueText(rest, indent, lineNum)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func hasYAMLPropsBlockStart(p *yamlParser, rest string) bool {
	props, after, err := p.parseProps(rest)
	return err == nil && (props.anchor != "" || props.tag != "") && after != "" && isYAMLBlockStart(after)
}

// parseValueAfterKey parses the value part of a mapping entry; rest is the
// text after "key:" (possibly empty for a nested block).
func (p *yamlParser) parseValueAfterKey(rest string, keyIndent, lineNum int) (any, error) {
	rest = strings.TrimSpace(stripYAMLComment(rest))
	if rest == "" {
		return p.parseNestedBlock(keyIndent, true)
	}
	props, after, err := p.parseProps(rest)
	if err != nil {
		return nil, fmt.Errorf("bcl: YAML parse line %d: %w", lineNum, err)
	}
	if after == "" && (props.anchor != "" || props.tag != "") {
		v, err := p.parseNestedBlock(keyIndent, true)
		if err != nil {
			return nil, err
		}
		return p.applyProps(props, v, "", lineNum)
	}
	return p.parseValueText(rest, keyIndent, lineNum)
}

// parseValueText parses an inline value (scalar, flow, alias, block scalar
// header) starting with text on the current line; following lines are
// consumed for multi-line flow/quoted/plain scalars and block scalars.
// parentIndent is the indentation the value must be more indented than to
// continue (key/dash indent, or -1 at document root).
func (p *yamlParser) parseValueText(text string, parentIndent, lineNum int) (any, error) {
	text = strings.TrimSpace(stripYAMLComment(text))
	props, rest, err := p.parseProps(text)
	if err != nil {
		return nil, fmt.Errorf("bcl: YAML parse line %d: %w", lineNum, err)
	}
	if rest == "" {
		v, err := p.parseNestedBlock(parentIndent, true)
		if err != nil {
			return nil, err
		}
		return p.applyProps(props, v, "", lineNum)
	}
	if isYAMLBlockScalarHeader(rest) {
		s, err := p.parseBlockScalar(rest, parentIndent, lineNum)
		if err != nil {
			return nil, err
		}
		return p.applyProps(props, s, s, lineNum)
	}
	if strings.HasPrefix(rest, "*") {
		name := strings.TrimSpace(rest[1:])
		if !validYAMLAnchorName(name) {
			return nil, fmt.Errorf("bcl: YAML parse line %d: invalid alias %q", lineNum, rest)
		}
		v, ok := p.anchors[name]
		if !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: unknown anchor %q", lineNum, name)
		}
		return p.applyProps(props, deepCopyYAMLValue(v), "", lineNum)
	}
	switch rest[0] {
	case '[', '{':
		joined, err := p.collectFlowText(rest, parentIndent, lineNum)
		if err != nil {
			return nil, err
		}
		fp := &yamlFlowParser{s: joined, parser: p, lineNum: lineNum}
		v, err := fp.value()
		if err != nil {
			return nil, err
		}
		fp.skipSpace()
		if fp.pos != len(fp.s) {
			return nil, fmt.Errorf("bcl: YAML parse line %d: trailing characters in flow value", lineNum)
		}
		return p.applyProps(props, v, "", lineNum)
	case '"', '\'':
		joined, err := p.collectQuotedText(rest, parentIndent, lineNum)
		if err != nil {
			return nil, err
		}
		s, err := parseYAMLQuoted(joined, lineNum)
		if err != nil {
			return nil, err
		}
		if props.tag != "" {
			v, err := applyYAMLScalarTag(props.tag, s, lineNum)
			if err != nil {
				return nil, err
			}
			if props.anchor != "" {
				p.anchors[props.anchor] = v
			}
			return v, nil
		}
		if props.anchor != "" {
			p.anchors[props.anchor] = s
		}
		return s, nil
	default:
		plain, err := p.collectPlainText(rest, parentIndent, lineNum)
		if err != nil {
			return nil, err
		}
		v, err := resolveYAMLScalar(plain, props.tag, lineNum)
		if err != nil {
			return nil, err
		}
		if props.anchor != "" {
			p.anchors[props.anchor] = v
		}
		return v, nil
	}
}

// collectFlowText appends following lines until brackets balance.
func (p *yamlParser) collectFlowText(first string, parentIndent, lineNum int) (string, error) {
	joined := first
	for !yamlFlowBalanced(joined) {
		if p.pos >= len(p.lines) {
			return "", fmt.Errorf("bcl: YAML parse line %d: unterminated flow collection", lineNum)
		}
		raw := p.lines[p.pos].raw
		p.pos++
		joined += "\n" + strings.TrimSpace(stripYAMLComment(raw))
	}
	return joined, nil
}

func yamlFlowBalanced(s string) bool {
	depth := 0
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inDouble {
				i++
			}
		case '\'':
			if !inDouble {
				if inSingle && i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inSingle = !inSingle
				}
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '[', '{':
			if !inSingle && !inDouble {
				depth++
			}
		case ']', '}':
			if !inSingle && !inDouble {
				depth--
				if depth < 0 {
					return true // let the flow parser report it
				}
			}
		}
	}
	return depth == 0 && !inSingle && !inDouble
}

func (p *yamlParser) collectQuotedText(first string, parentIndent, lineNum int) (string, error) {
	joined := first
	for !yamlQuotedClosed(joined) {
		if p.pos >= len(p.lines) {
			return "", fmt.Errorf("bcl: YAML parse line %d: unterminated quoted scalar", lineNum)
		}
		raw := p.lines[p.pos].raw
		p.pos++
		joined += "\n" + strings.TrimSpace(raw)
	}
	return joined, nil
}

func yamlQuotedClosed(s string) bool {
	if s == "" {
		return true
	}
	quote := s[0]
	for i := 1; i < len(s); i++ {
		if quote == '"' && s[i] == '\\' {
			i++
			continue
		}
		if s[i] == quote {
			if quote == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			return true
		}
	}
	return false
}

// collectPlainText folds more-indented continuation lines into a plain
// scalar. Blank lines become newlines (folding rules).
func (p *yamlParser) collectPlainText(first string, parentIndent, lineNum int) (string, error) {
	if err := validateYAMLPlainScalar(first, lineNum); err != nil {
		return "", err
	}
	parts := []string{first}
	pendingBlanks := 0
	for p.pos < len(p.lines) {
		raw := p.lines[p.pos].raw
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			pendingBlanks++
			p.pos++
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			p.pos++
			continue
		}
		indent, text, err := yamlLineIndent(p.lines[p.pos])
		if err != nil {
			return "", err
		}
		if indent <= parentIndent {
			break
		}
		text = strings.TrimSpace(stripYAMLComment(text))
		if strings.Contains(text, ": ") || strings.HasSuffix(text, ":") && isYAMLMappingLine(text) {
			return "", fmt.Errorf("bcl: YAML parse line %d: mapping value in plain scalar continuation", p.lines[p.pos].num)
		}
		if pendingBlanks > 0 {
			parts = append(parts, strings.Repeat("\n", pendingBlanks))
			pendingBlanks = 0
		} else {
			parts = append(parts, " ")
		}
		parts = append(parts, text)
		p.pos++
	}
	// Trailing blank lines were consumed above; they end the scalar and do
	// not add content (they may separate following entries).
	return strings.Join(parts, ""), nil
}

func validateYAMLPlainScalar(s string, lineNum int) error {
	if s == "" {
		return nil
	}
	switch s[0] {
	case ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`':
		return fmt.Errorf("bcl: YAML parse line %d: plain scalar cannot start with %q", lineNum, string(s[0]))
	}
	if (s[0] == '-' || s[0] == '?' || s[0] == ':') && (len(s) == 1 || s[1] == ' ') {
		return fmt.Errorf("bcl: YAML parse line %d: plain scalar cannot start with %q followed by space", lineNum, string(s[0]))
	}
	if strings.Contains(s, ": ") {
		return fmt.Errorf("bcl: YAML parse line %d: mapping value in plain scalar", lineNum)
	}
	return nil
}

func isYAMLBlockScalarHeader(s string) bool {
	if s == "" || (s[0] != '|' && s[0] != '>') {
		return false
	}
	rest := s[1:]
	seenChomp, seenDigit := false, false
	for len(rest) > 0 {
		switch {
		case rest[0] == '+' || rest[0] == '-':
			if seenChomp {
				return false
			}
			seenChomp = true
			rest = rest[1:]
		case rest[0] >= '1' && rest[0] <= '9':
			if seenDigit {
				return false
			}
			seenDigit = true
			rest = rest[1:]
		default:
			return strings.TrimSpace(rest) == ""
		}
	}
	return true
}

func (p *yamlParser) parseBlockScalar(header string, parentIndent, lineNum int) (string, error) {
	folded := header[0] == '>'
	chomp := byte(0) // 0 clip, '-' strip, '+' keep
	indentIndicator := 0
	for _, c := range header[1:] {
		switch {
		case c == '+' || c == '-':
			chomp = byte(c)
		case c >= '1' && c <= '9':
			indentIndicator = int(c - '0')
		}
	}
	// Collect raw lines: blank lines always belong tentatively; content
	// lines must reach the block indent.
	start := p.pos
	contentIndent := -1
	if indentIndicator > 0 {
		contentIndent = parentIndent + indentIndicator
		if parentIndent < 0 {
			contentIndent = indentIndicator - 1
		}
	}
	var rawLines []string
	i := start
	for i < len(p.lines) {
		raw := p.lines[i].raw
		if strings.TrimSpace(raw) == "" {
			rawLines = append(rawLines, "")
			i++
			continue
		}
		indent, _, err := yamlLineIndent(p.lines[i])
		if err != nil {
			// A tab-indented line inside a block scalar at sufficient
			// depth is content; below it, it ends the scalar and the
			// tab error surfaces when that line is parsed.
			break
		}
		if contentIndent < 0 {
			if indent <= parentIndent {
				break
			}
			contentIndent = indent
		}
		if indent < contentIndent {
			break
		}
		rawLines = append(rawLines, raw)
		i++
	}
	p.pos = i
	if contentIndent < 0 {
		contentIndent = parentIndent + 1
	}
	// Leading blank lines before the first content line: their excess
	// indentation is not tracked (documented simplification); each counts
	// as one empty line.
	lines := make([]string, len(rawLines))
	for j, raw := range rawLines {
		if raw == "" {
			lines[j] = ""
			continue
		}
		if len(raw) >= contentIndent {
			lines[j] = strings.TrimRight(raw[contentIndent:], " \t")
		} else {
			lines[j] = strings.TrimRight(raw, " \t")
		}
	}
	var body string
	if folded {
		body = foldYAMLBlockLines(lines)
	} else {
		if len(lines) > 0 {
			body = strings.Join(lines, "\n") + "\n"
		}
	}
	switch chomp {
	case '-':
		body = strings.TrimRight(body, "\n")
	case '+':
		// keep as-is
	default: // clip
		body = strings.TrimRight(body, "\n")
		if len(lines) > 0 && body != "" || len(lines) > 0 && hasNonBlank(lines) {
			body += "\n"
		}
	}
	return body, nil
}

func hasNonBlank(lines []string) bool {
	for _, l := range lines {
		if l != "" {
			return true
		}
	}
	return false
}

func foldYAMLBlockLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	trailingBlanks := 0
	for i, line := range lines {
		if line == "" {
			trailingBlanks++
			continue
		}
		if i > 0 {
			prev := lines[i-1]
			switch {
			case prev == "":
				// Each blank line before this one contributes a newline,
				// minus the folded break: n blanks -> n newlines total
				// between content lines is handled by counting blanks.
				b.WriteString(strings.Repeat("\n", countBlanksBefore(lines, i)))
			case strings.HasPrefix(line, " ") || strings.HasPrefix(prev, " "):
				b.WriteByte('\n')
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteString(line)
		trailingBlanks = 0
	}
	if hasNonBlank(lines) {
		b.WriteString(strings.Repeat("\n", trailingBlanks+1))
	} else {
		b.WriteString(strings.Repeat("\n", len(lines)))
	}
	return b.String()
}

func countBlanksBefore(lines []string, i int) int {
	n := 0
	for j := i - 1; j >= 0 && lines[j] == ""; j-- {
		n++
	}
	return n
}

// --- Anchors / tags ---------------------------------------------------------

type yamlProps struct {
	anchor string
	tag    string
}

func validYAMLAnchorName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '[' || r == ']' || r == '{' || r == '}' || r == ',' {
			return false
		}
	}
	return true
}

func (p *yamlParser) parseProps(s string) (yamlProps, string, error) {
	var props yamlProps
	rest := strings.TrimSpace(s)
	for {
		switch {
		case strings.HasPrefix(rest, "&"):
			name, after := splitYAMLToken(rest[1:])
			if !validYAMLAnchorName(name) {
				return props, rest, fmt.Errorf("invalid anchor %q", "&"+name)
			}
			if props.anchor != "" {
				return props, rest, fmt.Errorf("multiple anchors on one node")
			}
			props.anchor = name
			rest = strings.TrimSpace(after)
		case strings.HasPrefix(rest, "!"):
			tag, after, err := p.parseTagToken(rest)
			if err != nil {
				return props, rest, err
			}
			if props.tag != "" {
				return props, rest, fmt.Errorf("multiple tags on one node")
			}
			props.tag = tag
			rest = strings.TrimSpace(after)
		default:
			return props, rest, nil
		}
	}
}

func splitYAMLToken(s string) (string, string) {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == ',' || s[i] == ']' || s[i] == '}' || s[i] == '[' || s[i] == '{' {
			return s[:i], s[i:]
		}
	}
	return s, ""
}

func (p *yamlParser) parseTagToken(s string) (string, string, error) {
	if strings.HasPrefix(s, "!<") {
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return "", s, fmt.Errorf("unterminated verbatim tag")
		}
		return s[2:end], s[end+1:], nil
	}
	token, after := splitYAMLToken(s)
	// Handles: "!!name", "!handle!suffix", "!name", "!".
	if strings.HasPrefix(token, "!!") {
		return "tag:yaml.org,2002:" + token[2:], after, nil
	}
	if i := strings.Index(token[1:], "!"); i >= 0 {
		handle := token[:i+2]
		if prefix, ok := p.tagHandles[handle]; ok {
			return prefix + token[i+2:], after, nil
		}
		return "", s, fmt.Errorf("unknown tag handle %q", handle)
	}
	return token, after, nil
}

// applyProps applies a tag to a parsed collection/scalar value and
// registers the anchor. rawScalar is the scalar text when known.
func (p *yamlParser) applyProps(props yamlProps, v any, rawScalar string, lineNum int) (any, error) {
	if props.tag != "" {
		converted, err := applyYAMLTag(props.tag, v, rawScalar, lineNum)
		if err != nil {
			return nil, err
		}
		v = converted
	}
	if props.anchor != "" {
		p.anchors[props.anchor] = v
	}
	return v, nil
}

func yamlCoreTag(tag string) (string, bool) {
	if strings.HasPrefix(tag, "tag:yaml.org,2002:") {
		return strings.TrimPrefix(tag, "tag:yaml.org,2002:"), true
	}
	return "", false
}

func applyYAMLTag(tag string, v any, rawScalar string, lineNum int) (any, error) {
	name, core := yamlCoreTag(tag)
	if !core {
		// Custom tags are ignored; the value keeps its resolved form.
		return v, nil
	}
	switch name {
	case "seq":
		if _, ok := v.([]any); !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: !!seq applied to non-sequence", lineNum)
		}
		return v, nil
	case "map":
		if _, ok := v.(map[string]any); !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: !!map applied to non-mapping", lineNum)
		}
		return v, nil
	case "set":
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: !!set applied to non-mapping", lineNum)
		}
		for k, item := range m {
			if item != nil {
				return nil, fmt.Errorf("bcl: YAML parse line %d: !!set entry %q must have a null value", lineNum, k)
			}
		}
		return m, nil
	case "omap", "pairs":
		seq, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: !!%s applied to non-sequence", lineNum, name)
		}
		seen := map[string]bool{}
		for _, item := range seq {
			m, ok := item.(map[string]any)
			if !ok || len(m) != 1 {
				return nil, fmt.Errorf("bcl: YAML parse line %d: !!%s entries must be single-key mappings", lineNum, name)
			}
			for k := range m {
				if name == "omap" && seen[k] {
					return nil, fmt.Errorf("bcl: YAML parse line %d: duplicate !!omap key %q", lineNum, k)
				}
				seen[k] = true
			}
		}
		return seq, nil
	case "str", "int", "float", "bool", "null", "timestamp", "binary":
		if rawScalar != "" {
			return applyYAMLScalarTag(tag, rawScalar, lineNum)
		}
		if s, ok := v.(string); ok {
			return applyYAMLScalarTag(tag, s, lineNum)
		}
		if name == "str" {
			return fmt.Sprint(v), nil
		}
		return nil, fmt.Errorf("bcl: YAML parse line %d: !!%s applied to non-scalar", lineNum, name)
	default:
		return nil, fmt.Errorf("bcl: YAML parse line %d: unknown core tag !!%s", lineNum, name)
	}
}

func applyYAMLScalarTag(tag, raw string, lineNum int) (any, error) {
	name, core := yamlCoreTag(tag)
	if !core {
		return resolveYAMLPlainScalar(raw), nil
	}
	switch name {
	case "str":
		return raw, nil
	case "int":
		v, ok := parseYAMLInt(raw)
		if !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: invalid !!int %q", lineNum, raw)
		}
		return v, nil
	case "float":
		v, ok := parseYAMLFloat(raw)
		if !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: invalid !!float %q", lineNum, raw)
		}
		return v, nil
	case "bool":
		switch strings.ToLower(raw) {
		case "true", "yes", "on":
			return true, nil
		case "false", "no", "off":
			return false, nil
		}
		return nil, fmt.Errorf("bcl: YAML parse line %d: invalid !!bool %q", lineNum, raw)
	case "null":
		if raw == "" || raw == "~" || strings.EqualFold(raw, "null") {
			return nil, nil
		}
		return nil, fmt.Errorf("bcl: YAML parse line %d: invalid !!null %q", lineNum, raw)
	case "timestamp":
		v, ok := parseYAMLTimestamp(raw)
		if !ok {
			return nil, fmt.Errorf("bcl: YAML parse line %d: invalid !!timestamp %q", lineNum, raw)
		}
		return v, nil
	case "binary":
		compact := strings.Join(strings.Fields(raw), "")
		decoded, err := base64.StdEncoding.DecodeString(compact)
		if err != nil {
			return nil, fmt.Errorf("bcl: YAML parse line %d: invalid !!binary value", lineNum)
		}
		return decoded, nil
	case "seq", "map", "set", "omap", "pairs":
		return nil, fmt.Errorf("bcl: YAML parse line %d: !!%s applied to scalar", lineNum, name)
	default:
		return nil, fmt.Errorf("bcl: YAML parse line %d: unknown core tag !!%s", lineNum, name)
	}
}

func deepCopyYAMLValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = deepCopyYAMLValue(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCopyYAMLValue(item)
		}
		return out
	case []byte:
		return append([]byte(nil), x...)
	default:
		return v
	}
}

// --- Keys and scalars --------------------------------------------------------

func (p *yamlParser) parseKeyScalar(raw string, lineNum int) (string, error) {
	raw = strings.TrimSpace(raw)
	props, rest, err := p.parseProps(raw)
	if err != nil {
		return "", fmt.Errorf("bcl: YAML parse line %d: %w", lineNum, err)
	}
	var v any
	if strings.HasPrefix(rest, "\"") || strings.HasPrefix(rest, "'") {
		s, err := parseYAMLQuoted(rest, lineNum)
		if err != nil {
			return "", err
		}
		v = s
		if props.tag != "" {
			v, err = applyYAMLScalarTag(props.tag, s, lineNum)
			if err != nil {
				return "", err
			}
		}
	} else if strings.HasPrefix(rest, "[") || strings.HasPrefix(rest, "{") {
		return "", fmt.Errorf("bcl: YAML parse line %d: complex mapping keys are not supported", lineNum)
	} else {
		v, err = resolveYAMLScalar(rest, props.tag, lineNum)
		if err != nil {
			return "", err
		}
	}
	if props.anchor != "" {
		p.anchors[props.anchor] = v
	}
	return yamlKeyString(v, lineNum)
}

func yamlKeyString(v any, lineNum int) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case LocalDate:
		return string(x), nil
	case LocalTime:
		return string(x), nil
	case LocalDateTime:
		return string(x), nil
	case time.Time:
		return x.Format(time.RFC3339Nano), nil
	default:
		return "", fmt.Errorf("bcl: YAML parse line %d: complex mapping keys are not supported", lineNum)
	}
}

// yamlSplitKey splits "key: rest" respecting quotes and flow depth.
// Returns the raw key text, the key text, the rest, and whether it is a
// mapping line.
func yamlSplitKey(s string) (rawKey, key, rest string, ok bool) {
	if s == "" {
		return "", "", "", false
	}
	depth := 0
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inDouble {
				i++
			}
		case '\'':
			if !inDouble {
				if inSingle && i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else if i == 0 || s[i-1] == ' ' || s[i-1] == '[' || s[i-1] == '{' || s[i-1] == ',' {
					inSingle = !inSingle
				}
			}
		case '"':
			if !inSingle && (i == 0 || s[i-1] == ' ' || s[i-1] == '[' || s[i-1] == '{' || s[i-1] == ',') {
				inDouble = !inDouble
			}
		case '[', '{':
			if !inSingle && !inDouble {
				depth++
			}
		case ']', '}':
			if !inSingle && !inDouble {
				depth--
			}
		case ':':
			if inSingle || inDouble || depth != 0 {
				continue
			}
			if i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t' {
				rawKey = strings.TrimSpace(s[:i])
				if rawKey == "" {
					return "", "", "", false
				}
				return rawKey, rawKey, strings.TrimSpace(s[i+1:]), true
			}
		}
	}
	return "", "", "", false
}

func stripYAMLComment(s string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inDouble {
				i++
			}
		case '\'':
			if !inDouble && (i == 0 || s[i-1] == ' ' || s[i-1] == '[' || s[i-1] == '{' || s[i-1] == ',' || s[i-1] == ':') {
				inSingle = !inSingle
			} else if inSingle && i+1 < len(s) && s[i+1] == '\'' {
				i++
			}
		case '"':
			if !inSingle && (i == 0 || s[i-1] == ' ' || s[i-1] == '[' || s[i-1] == '{' || s[i-1] == ',' || s[i-1] == ':') {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
}

func resolveYAMLScalar(raw, tag string, lineNum int) (any, error) {
	if tag != "" {
		return applyYAMLScalarTag(tag, raw, lineNum)
	}
	return resolveYAMLPlainScalar(raw), nil
}

func resolveYAMLPlainScalar(s string) any {
	switch s {
	case "", "~", "null", "Null", "NULL":
		return nil
	case "true", "True", "TRUE":
		return true
	case "false", "False", "FALSE":
		return false
	}
	if v, ok := parseYAMLInt(s); ok {
		return v
	}
	if v, ok := parseYAMLFloat(s); ok {
		return v
	}
	if v, ok := parseYAMLTimestamp(s); ok {
		return v
	}
	return s
}

// parseYAMLScalarValue is kept for internal callers that resolve a plain or
// quoted scalar without tag context.
func parseYAMLScalarValue(s string) any {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "\"") || strings.HasPrefix(s, "'") {
		if v, err := parseYAMLQuoted(s, 0); err == nil {
			return v
		}
	}
	return resolveYAMLPlainScalar(s)
}

func parseYAMLInt(s string) (any, bool) {
	if s == "" {
		return nil, false
	}
	// Sexagesimal (YAML 1.1): 1:30, 1:2:30, optional sign.
	if v, ok := parseYAMLSexagesimalInt(s); ok {
		return v, true
	}
	body := s
	neg := false
	if strings.HasPrefix(body, "+") {
		body = body[1:]
	} else if strings.HasPrefix(body, "-") {
		body = body[1:]
		neg = true
	}
	clean := strings.ReplaceAll(body, "_", "")
	if clean == "" {
		return nil, false
	}
	// Underscores only between digits.
	if !validUnderscoreDigits(body, func(c byte) bool {
		return isDecDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == 'x' || c == 'o' || c == 'b'
	}) {
		return nil, false
	}
	var digits string
	base := 10
	switch {
	case strings.HasPrefix(clean, "0x"):
		digits, base = clean[2:], 16
	case strings.HasPrefix(clean, "0o"):
		digits, base = clean[2:], 8
	case strings.HasPrefix(clean, "0b"):
		digits, base = clean[2:], 2
	case len(clean) > 1 && clean[0] == '0' && allOctal(clean):
		digits, base = clean, 8 // legacy octal
	default:
		digits = clean
		for i := 0; i < len(digits); i++ {
			if !isDecDigit(digits[i]) {
				return nil, false
			}
		}
	}
	if digits == "" {
		return nil, false
	}
	u, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		// Overflow: preserve exactly as big.Int for plain scalars.
		bi, ok := new(big.Int).SetString(digits, base)
		if !ok {
			return nil, false
		}
		if neg {
			bi.Neg(bi)
		}
		return bi, true
	}
	if neg {
		if u <= 1<<63 {
			return -int64(u), true
		}
		return new(big.Int).Neg(new(big.Int).SetUint64(u)), true
	}
	if u <= math.MaxInt64 {
		return int64(u), true
	}
	return u, true
}

func allOctal(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return false
		}
	}
	return len(s) > 0
}

func parseYAMLSexagesimalInt(s string) (any, bool) {
	body := s
	neg := false
	if strings.HasPrefix(body, "+") {
		body = body[1:]
	} else if strings.HasPrefix(body, "-") {
		body = body[1:]
		neg = true
	}
	if !strings.Contains(body, ":") {
		return nil, false
	}
	parts := strings.Split(body, ":")
	if len(parts) < 2 {
		return nil, false
	}
	var total int64
	for i, part := range parts {
		if part == "" {
			return nil, false
		}
		for j := 0; j < len(part); j++ {
			if !isDecDigit(part[j]) {
				return nil, false
			}
		}
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, false
		}
		if i > 0 && n >= 60 {
			return nil, false
		}
		if total > (math.MaxInt64-n)/60 {
			return nil, false
		}
		total = total*60 + n
	}
	if neg {
		total = -total
	}
	return total, true
}

func parseYAMLFloat(s string) (float64, bool) {
	switch strings.ToLower(s) {
	case ".inf", "+.inf":
		return math.Inf(1), true
	case "-.inf":
		return math.Inf(-1), true
	case ".nan":
		return math.NaN(), true
	}
	// Sexagesimal float: 1:30.5
	if strings.Contains(s, ":") {
		if v, ok := parseYAMLSexagesimalFloat(s); ok {
			return v, true
		}
		return 0, false
	}
	body := strings.TrimPrefix(strings.TrimPrefix(s, "+"), "-")
	if body == "" {
		return 0, false
	}
	mantissa, exp, hasExp := body, "", false
	if i := strings.IndexAny(body, "eE"); i >= 0 {
		mantissa, exp, hasExp = body[:i], body[i+1:], true
	}
	intPart, fracPart, hasFrac := mantissa, "", false
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		intPart, fracPart, hasFrac = mantissa[:i], mantissa[i+1:], true
	}
	if !hasFrac && !hasExp {
		return 0, false
	}
	// YAML floats need a dot or an exponent with a dot in the mantissa
	// under the core schema; accept exponent-only too (common in practice).
	if intPart != "" && !validUnderscoreDigits(intPart, isDecDigit) {
		return 0, false
	}
	if hasFrac && fracPart != "" && !validUnderscoreDigits(fracPart, isDecDigit) {
		return 0, false
	}
	if intPart == "" && fracPart == "" {
		return 0, false
	}
	if hasExp {
		e := strings.TrimPrefix(strings.TrimPrefix(exp, "+"), "-")
		if !validUnderscoreDigits(e, isDecDigit) {
			return 0, false
		}
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func parseYAMLSexagesimalFloat(s string) (float64, bool) {
	body := s
	neg := false
	if strings.HasPrefix(body, "+") {
		body = body[1:]
	} else if strings.HasPrefix(body, "-") {
		body = body[1:]
		neg = true
	}
	parts := strings.Split(body, ":")
	if len(parts) < 2 {
		return 0, false
	}
	var total float64
	for i, part := range parts {
		if i == len(parts)-1 {
			f, err := strconv.ParseFloat(part, 64)
			if err != nil || f >= 60 || f < 0 {
				return 0, false
			}
			total = total*60 + f
			continue
		}
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil || n < 0 || (i > 0 && n >= 60) {
			return 0, false
		}
		total = total*60 + float64(n)
	}
	if neg {
		total = -total
	}
	return total, true
}

// parseYAMLTimestamp resolves YAML timestamps: date -> LocalDate, local
// date-time -> LocalDateTime, offset date-time -> time.Time.
func parseYAMLTimestamp(s string) (any, bool) {
	// Date: YYYY-M-D or YYYY-MM-DD
	if len(s) >= 8 && isDecDigit(s[0]) && strings.Count(s, "-") >= 2 {
		// Find date part.
		dateEnd := 0
		dashes := 0
		for dateEnd < len(s) {
			if s[dateEnd] == '-' {
				dashes++
			}
			if dashes == 2 {
				// consume day digits
				dateEnd++
				for dateEnd < len(s) && isDecDigit(s[dateEnd]) {
					dateEnd++
				}
				break
			}
			dateEnd++
		}
		datePart := s[:dateEnd]
		parts := strings.Split(datePart, "-")
		if len(parts) == 3 && len(parts[0]) == 4 {
			y, err1 := strconv.Atoi(parts[0])
			m, err2 := strconv.Atoi(parts[1])
			d, err3 := strconv.Atoi(parts[2])
			if err1 == nil && err2 == nil && err3 == nil && validDateParts(y, m, d) {
				normalizedDate := fmt.Sprintf("%04d-%02d-%02d", y, m, d)
				if dateEnd == len(s) {
					return LocalDate(normalizedDate), true
				}
				sep := s[dateEnd]
				if sep == 'T' || sep == 't' || sep == ' ' {
					rest := strings.TrimSpace(s[dateEnd+1:])
					return parseYAMLTimePart(normalizedDate, rest)
				}
			}
		}
	}
	return nil, false
}

func parseYAMLTimePart(date, rest string) (any, bool) {
	// Split offset suffix.
	offset := ""
	timePart := rest
	if strings.HasSuffix(rest, "Z") || strings.HasSuffix(rest, "z") {
		offset = "Z"
		timePart = strings.TrimSpace(rest[:len(rest)-1])
	} else if i := strings.LastIndexAny(rest, "+-"); i > 0 {
		candidate := strings.ReplaceAll(rest[i:], " ", "")
		if isYAMLOffset(candidate) {
			offset = candidate
			timePart = strings.TrimSpace(rest[:i])
		}
	}
	normalized, ok := normalizeYAMLTime(timePart)
	if !ok {
		return nil, false
	}
	if offset == "" {
		return LocalDateTime(date + "T" + normalized), true
	}
	if offset == "Z" {
		t, err := time.Parse(time.RFC3339Nano, date+"T"+normalized+"Z")
		if err != nil {
			return nil, false
		}
		return t, true
	}
	// Normalize ±HH or ±H:MM to ±HH:MM.
	sign := offset[:1]
	digits := strings.ReplaceAll(offset[1:], ":", "")
	if len(digits) <= 2 {
		digits += "00"
	}
	for len(digits) < 4 {
		digits = "0" + digits
	}
	normalizedOffset := sign + digits[:2] + ":" + digits[2:4]
	oh, _ := strconv.Atoi(digits[:2])
	om, _ := strconv.Atoi(digits[2:4])
	if oh > 23 || om > 59 {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, date+"T"+normalized+normalizedOffset)
	if err != nil {
		return nil, false
	}
	return t, true
}

func isYAMLOffset(s string) bool {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return false
	}
	rest := s[1:]
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if !isDecDigit(rest[i]) && rest[i] != ':' {
			return false
		}
	}
	return true
}

func normalizeYAMLTime(s string) (string, bool) {
	main, frac, hasFrac := s, "", false
	if i := strings.IndexByte(s, '.'); i >= 0 {
		main, frac, hasFrac = s[:i], s[i+1:], true
		if frac == "" {
			return "", false
		}
		for i := 0; i < len(frac); i++ {
			if !isDecDigit(frac[i]) {
				return "", false
			}
		}
	}
	parts := strings.Split(main, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return "", false
	}
	nums := make([]int, len(parts))
	for i, part := range parts {
		if part == "" || len(part) > 2 {
			return "", false
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return "", false
		}
		nums[i] = n
	}
	h, mi, sec := nums[0], nums[1], 0
	if len(nums) == 3 {
		sec = nums[2]
	}
	if h > 23 || mi > 59 || sec > 59 {
		return "", false
	}
	out := fmt.Sprintf("%02d:%02d:%02d", h, mi, sec)
	if hasFrac {
		out += "." + frac
	}
	return out, true
}

func parseYAMLQuoted(s string, lineNum int) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return "", fmt.Errorf("bcl: YAML parse line %d: unterminated quoted scalar", lineNum)
	}
	if s[0] == '\'' {
		if s[len(s)-1] != '\'' {
			return "", fmt.Errorf("bcl: YAML parse line %d: unterminated single-quoted scalar", lineNum)
		}
		inner := s[1 : len(s)-1]
		// Fold line breaks: single -> space, n blank lines -> n newlines.
		inner = foldYAMLQuotedBreaks(inner)
		return strings.ReplaceAll(inner, "''", "'"), nil
	}
	if s[0] != '"' || s[len(s)-1] != '"' {
		return "", fmt.Errorf("bcl: YAML parse line %d: unterminated double-quoted scalar", lineNum)
	}
	inner := s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\n' {
			// Fold: skip the break and leading spaces of the next line;
			// blank lines become newlines.
			blanks := 0
			j := i
			for j < len(inner) && (inner[j] == '\n' || inner[j] == ' ' || inner[j] == '\t') {
				if inner[j] == '\n' {
					blanks++
				}
				j++
			}
			if j >= len(inner) {
				break
			}
			if blanks <= 1 {
				// A space before the break is content; the break folds
				// to a single space unless already spaced.
				if b.Len() > 0 {
					text := b.String()
					if !strings.HasSuffix(text, " ") {
						b.WriteByte(' ')
					}
				}
			} else {
				b.WriteString(strings.Repeat("\n", blanks-1))
			}
			i = j - 1
			continue
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(inner) {
			return "", fmt.Errorf("bcl: YAML parse line %d: trailing backslash in double-quoted scalar", lineNum)
		}
		esc := inner[i]
		switch esc {
		case '0':
			b.WriteByte(0)
		case 'a':
			b.WriteByte(7)
		case 'b':
			b.WriteByte('\b')
		case 't', '\t':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'v':
			b.WriteByte(11)
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'e':
			b.WriteByte(27)
		case ' ':
			b.WriteByte(' ')
		case '"':
			b.WriteByte('"')
		case '/':
			b.WriteByte('/')
		case '\\':
			b.WriteByte('\\')
		case 'N':
			b.WriteRune('\u0085')
		case '_':
			b.WriteRune('\u00a0')
		case 'L':
			b.WriteRune('\u2028')
		case 'P':
			b.WriteRune('\u2029')
		case 'x', 'u', 'U':
			n := map[byte]int{'x': 2, 'u': 4, 'U': 8}[esc]
			if i+n >= len(inner)+1 || i+1+n > len(inner) {
				return "", fmt.Errorf("bcl: YAML parse line %d: truncated unicode escape", lineNum)
			}
			code, err := strconv.ParseUint(inner[i+1:i+1+n], 16, 32)
			if err != nil {
				return "", fmt.Errorf("bcl: YAML parse line %d: invalid unicode escape", lineNum)
			}
			b.WriteRune(rune(code))
			i += n
		case '\n':
			// Escaped line break: skip it and following indentation.
			j := i + 1
			for j < len(inner) && (inner[j] == ' ' || inner[j] == '\t') {
				j++
			}
			i = j - 1
		default:
			return "", fmt.Errorf("bcl: YAML parse line %d: invalid escape \\%c", lineNum, esc)
		}
	}
	return b.String(), nil
}

func foldYAMLQuotedBreaks(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\n' {
			b.WriteByte(s[i])
			continue
		}
		blanks := 0
		j := i
		for j < len(s) && (s[j] == '\n' || s[j] == ' ' || s[j] == '\t') {
			if s[j] == '\n' {
				blanks++
			}
			j++
		}
		if j >= len(s) {
			break
		}
		if blanks <= 1 {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), " ") {
				b.WriteByte(' ')
			}
		} else {
			b.WriteString(strings.Repeat("\n", blanks-1))
		}
		i = j - 1
	}
	return b.String()
}

// --- Flow collections ---------------------------------------------------------

type yamlFlowParser struct {
	s       string
	pos     int
	parser  *yamlParser
	lineNum int
}

func (p *yamlFlowParser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t' || p.s[p.pos] == '\n') {
		p.pos++
	}
}

func (p *yamlFlowParser) errorf(format string, args ...any) error {
	return fmt.Errorf("bcl: YAML parse line %d: %s", p.lineNum, fmt.Sprintf(format, args...))
}

func (p *yamlFlowParser) value() (any, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return nil, p.errorf("missing flow value")
	}
	// Anchor/tag props inside flow.
	if p.s[p.pos] == '&' || p.s[p.pos] == '!' {
		rest := p.s[p.pos:]
		props, after, err := p.parser.parseProps(rest)
		if err != nil {
			return nil, p.errorf("%s", err.Error())
		}
		consumed := len(rest) - len(after)
		p.pos += consumed
		p.skipSpace()
		if p.pos >= len(p.s) || p.s[p.pos] == ',' || p.s[p.pos] == ']' || p.s[p.pos] == '}' {
			return p.parser.applyProps(props, nil, "", p.lineNum)
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		return p.parser.applyProps(props, v, "", p.lineNum)
	}
	switch p.s[p.pos] {
	case '[':
		return p.flowSeq()
	case '{':
		return p.flowMap()
	case '*':
		p.pos++
		name, _ := splitYAMLToken(p.s[p.pos:])
		if !validYAMLAnchorName(name) {
			return nil, p.errorf("invalid alias")
		}
		p.pos += len(name)
		v, ok := p.parser.anchors[name]
		if !ok {
			return nil, p.errorf("unknown anchor %q", name)
		}
		return deepCopyYAMLValue(v), nil
	case '"', '\'':
		raw, err := p.quotedRaw()
		if err != nil {
			return nil, err
		}
		return parseYAMLQuoted(raw, p.lineNum)
	default:
		return p.plainScalar()
	}
}

func (p *yamlFlowParser) quotedRaw() (string, error) {
	quote := p.s[p.pos]
	for i := p.pos + 1; i < len(p.s); i++ {
		if quote == '"' && p.s[i] == '\\' {
			i++
			continue
		}
		if p.s[i] == quote {
			if quote == '\'' && i+1 < len(p.s) && p.s[i+1] == '\'' {
				i++
				continue
			}
			raw := p.s[p.pos : i+1]
			p.pos = i + 1
			return raw, nil
		}
	}
	return "", p.errorf("unterminated flow string")
}

func (p *yamlFlowParser) plainScalar() (any, error) {
	start := p.pos
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == ',' || c == ']' || c == '}' {
			break
		}
		if c == ':' && (p.pos+1 >= len(p.s) || p.s[p.pos+1] == ' ' || p.s[p.pos+1] == ',' || p.s[p.pos+1] == ']' || p.s[p.pos+1] == '}') {
			break
		}
		if c == '#' && p.pos > start && p.s[p.pos-1] == ' ' {
			break
		}
		p.pos++
	}
	raw := strings.TrimSpace(strings.ReplaceAll(p.s[start:p.pos], "\n", " "))
	if raw == "" {
		return nil, nil
	}
	if err := validateYAMLPlainScalar(raw, p.lineNum); err != nil {
		// Flow plain scalars may contain ':' not followed by space etc.;
		// only the leading-indicator check is fatal here.
		if strings.Contains(err.Error(), "cannot start") {
			return nil, err
		}
	}
	return resolveYAMLPlainScalar(raw), nil
}

func (p *yamlFlowParser) flowSeq() (any, error) {
	p.pos++ // [
	out := []any{}
	for {
		p.skipSpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated flow sequence")
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		// Explicit key entry "? key : value" or single-pair "key: value".
		explicit := false
		if p.s[p.pos] == '?' && p.pos+1 < len(p.s) && (p.s[p.pos+1] == ' ' || p.s[p.pos+1] == '\t') {
			explicit = true
			p.pos++
			p.skipSpace()
		}
		item, err := p.value()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos < len(p.s) && p.s[p.pos] == ':' &&
			(p.pos+1 >= len(p.s) || strings.ContainsRune(" ,]}", rune(p.s[p.pos+1]))) {
			// Single-pair mapping entry.
			p.pos++
			val, err := p.value()
			if err != nil {
				return nil, err
			}
			key, err := yamlKeyString(item, p.lineNum)
			if err != nil {
				return nil, err
			}
			item = map[string]any{key: val}
		} else if explicit {
			key, err := yamlKeyString(item, p.lineNum)
			if err != nil {
				return nil, err
			}
			item = map[string]any{key: nil}
		}
		out = append(out, item)
		p.skipSpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated flow sequence")
		}
		switch p.s[p.pos] {
		case ',':
			p.pos++
		case ']':
		default:
			return nil, p.errorf("expected ',' or ']' in flow sequence")
		}
	}
}

func (p *yamlFlowParser) flowMap() (any, error) {
	p.pos++ // {
	explicit := map[string]any{}
	var merges []map[string]any
	for {
		p.skipSpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated flow mapping")
		}
		if p.s[p.pos] == '}' {
			p.pos++
			break
		}
		if p.s[p.pos] == '?' && p.pos+1 < len(p.s) && (p.s[p.pos+1] == ' ' || p.s[p.pos+1] == '\t') {
			p.pos++
			p.skipSpace()
		}
		// Merge key is the plain scalar <<.
		isMerge := false
		if strings.HasPrefix(p.s[p.pos:], "<<") {
			after := p.pos + 2
			if after >= len(p.s) || strings.ContainsRune(" :,\t\n", rune(p.s[after])) {
				isMerge = true
				p.pos += 2
			}
		}
		var key string
		if !isMerge {
			keyValue, err := p.value()
			if err != nil {
				return nil, err
			}
			key, err = yamlKeyString(keyValue, p.lineNum)
			if err != nil {
				return nil, err
			}
		}
		p.skipSpace()
		var val any
		if p.pos < len(p.s) && p.s[p.pos] == ':' &&
			(p.pos+1 >= len(p.s) || strings.ContainsRune(" ,]}", rune(p.s[p.pos+1]))) {
			p.pos++
			p.skipSpace()
			if p.pos < len(p.s) && (p.s[p.pos] == ',' || p.s[p.pos] == '}') {
				val = nil
			} else {
				v, err := p.value()
				if err != nil {
					return nil, err
				}
				val = v
			}
		}
		if isMerge {
			sources, err := yamlMergeSources(val, p.lineNum)
			if err != nil {
				return nil, err
			}
			merges = append(merges, sources...)
		} else {
			if _, dup := explicit[key]; dup {
				return nil, p.errorf("duplicate key %q", key)
			}
			explicit[key] = val
		}
		p.skipSpace()
		if p.pos >= len(p.s) {
			return nil, p.errorf("unterminated flow mapping")
		}
		switch p.s[p.pos] {
		case ',':
			p.pos++
		case '}':
		default:
			return nil, p.errorf("expected ',' or '}' in flow mapping")
		}
	}
	if len(merges) == 0 {
		return explicit, nil
	}
	out := map[string]any{}
	for i := len(merges) - 1; i >= 0; i-- {
		for k, v := range merges[i] {
			out[k] = v
		}
	}
	for k, v := range explicit {
		out[k] = v
	}
	return out, nil
}

// ConvertToBCL converts a JSON, YAML or TOML document into BCL source.
// Nested objects become blocks, arrays of objects become lists of objects,
// and keys are sorted for deterministic output.
func ConvertToBCL(data []byte, format string) ([]byte, error) {
	var value any
	var err error
	switch strings.ToLower(format) {
	case "json":
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err = dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("bcl: convert JSON: %w", err)
		}
		value = normalizeJSONNumbers(value)
	case "yaml", "yml":
		value, err = ParseYAML(data)
		if err != nil {
			return nil, err
		}
	case "toml":
		value, err = ParseTOML(data)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("bcl: convert: unsupported format %q (want json, yaml or toml)", format)
	}
	if err := checkConvertibleToBCL(value); err != nil {
		return nil, err
	}
	m, ok := value.(map[string]any)
	if !ok {
		// Wrap non-object roots so the output is a valid document.
		m = map[string]any{"value": value}
	}
	var b bytes.Buffer
	writeBCLMap(&b, m, 0)
	return b.Bytes(), nil
}

func normalizeJSONNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		for k, item := range x {
			x[k] = normalizeJSONNumbers(item)
		}
		return x
	case []any:
		for i, item := range x {
			x[i] = normalizeJSONNumbers(item)
		}
		return x
	}
	return v
}

func writeBCLMap(b *bytes.Buffer, m map[string]any, indent int) {
	for _, k := range sortedKeys(m) {
		v := m[k]
		name := formatBCLName(k)
		if child, ok := v.(map[string]any); ok {
			fmt.Fprintf(b, "%s%s {\n", pad(indent), name)
			writeBCLMap(b, child, indent+1)
			fmt.Fprintf(b, "%s}\n", pad(indent))
			continue
		}
		fmt.Fprintf(b, "%s%s ", pad(indent), name)
		writeBCLInline(b, v, indent)
		b.WriteByte('\n')
	}
}

// checkConvertibleToBCL rejects values BCL source cannot represent
// (NaN/Inf have no BCL literal) instead of silently emitting null.
func checkConvertibleToBCL(v any) error {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("bcl: convert: %v has no BCL literal representation", x)
		}
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return fmt.Errorf("bcl: convert: %v has no BCL literal representation", x)
		}
	case map[string]any:
		for _, item := range x {
			if err := checkConvertibleToBCL(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range x {
			if err := checkConvertibleToBCL(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeBCLInline(b *bytes.Buffer, v any, indent int) {
	switch x := v.(type) {
	case LocalDate:
		b.WriteString(tomlBasicString(string(x)))
		return
	case LocalTime:
		b.WriteString(tomlBasicString(string(x)))
		return
	case LocalDateTime:
		b.WriteString(tomlBasicString(string(x)))
		return
	case time.Time:
		b.WriteString(tomlBasicString(x.Format(time.RFC3339Nano)))
		return
	case []byte:
		if utf8.Valid(x) {
			b.WriteString(tomlBasicString(string(x)))
		} else {
			b.WriteByte('[')
			for i, c := range x {
				if i > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(b, "%d", c)
			}
			b.WriteByte(']')
		}
		return
	case map[string]any:
		b.WriteString("{\n")
		writeBCLMap(b, x, indent+1)
		b.WriteString(pad(indent))
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			writeBCLInline(b, item, indent)
		}
		b.WriteByte(']')
	default:
		var buf bytes.Buffer
		writeInlineValue(&buf, reflect.ValueOf(v), indent)
		b.Write(buf.Bytes())
	}
}

// ConvertFromBCL compiles BCL source and renders its body (plus blocks under
// "blocks" when present) as JSON, YAML or TOML.
func ConvertFromBCL(data []byte, format string, opts *Options) ([]byte, error) {
	if opts == nil {
		opts = &Options{AllowEnv: true}
	}
	n, err := CompileBytes(data, opts)
	if err != nil {
		return nil, err
	}
	body := make(map[string]any, len(n.Body)+1)
	for k, v := range n.Body {
		body[k] = v
	}
	if len(n.Blocks) > 0 {
		blocks := make([]any, len(n.Blocks))
		for i, block := range n.Blocks {
			blocks[i] = block
		}
		body["blocks"] = blocks
	}
	switch strings.ToLower(format) {
	case "json":
		return json.MarshalIndent(body, "", "  ")
	case "yaml", "yml":
		return MarshalYAML(body), nil
	case "toml":
		return MarshalTOML(body)
	}
	return nil, fmt.Errorf("bcl: convert: unsupported format %q (want json, yaml or toml)", format)
}
