package bcl

// Interop additions: canonical encoding, a compact binary codec, TOML
// import/export and JSON/YAML/TOML <-> BCL conversion. These operate on the
// normalized value domain (nil, bool, numbers, string, []any,
// map[string]any) plus common Go values via reflection.

import (
	"bytes"
	"crypto/sha256"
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
// TOML export / import (subset: tables, arrays of tables, dotted/quoted keys,
// strings, integers incl. hex/octal/binary/underscores, floats, booleans,
// datetimes as RFC3339 strings, arrays, inline tables)
// ---------------------------------------------------------------------------

// MarshalTOML encodes a map (or Normalized body / struct) as TOML. Null map
// entries are omitted because TOML has no null; null inside an array is an
// error.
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
	enc, _ := json.Marshal(k)
	return string(enc)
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
		enc, _ := json.Marshal(x)
		b.Write(enc)
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case time.Time:
		b.WriteString(x.UTC().Format(time.RFC3339Nano))
	case time.Duration:
		enc, _ := json.Marshal(x.String())
		b.Write(enc)
	case []byte:
		enc, _ := json.Marshal(string(x))
		b.Write(enc)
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
		for i, k := range sortedKeys(x) {
			if x[k] == nil {
				continue
			}
			if i > 0 {
				b.WriteString(", ")
			}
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
		b.WriteString(x.Text('g', -1))
	case big.Float:
		b.WriteString(x.Text('g', -1))
	case *big.Rat:
		if s, ok := terminatingDecimal(x); ok {
			b.WriteString(s)
		} else {
			enc, _ := json.Marshal(x.RatString())
			b.Write(enc)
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
				b.WriteString("nan")
			} else if math.IsInf(f, 1) {
				b.WriteString("inf")
			} else if math.IsInf(f, -1) {
				b.WriteString("-inf")
			} else {
				b.Write(appendExactFloat(nil, f, rv.Type().Bits()))
			}
		case reflect.String:
			enc, _ := json.Marshal(rv.String())
			b.Write(enc)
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
		case reflect.Map:
			m, err := valueToStringMap(v)
			if err != nil {
				return err
			}
			return writeTOMLValue(b, m)
		case reflect.Struct:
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

// ParseTOML parses the TOML subset MarshalTOML emits, plus dotted keys,
// inline tables, literal strings and hex/octal/binary integers. Datetimes
// decode as RFC3339 strings, matching the normalized value domain.
func ParseTOML(data []byte) (map[string]any, error) {
	root := map[string]any{}
	current := root
	for lineNo, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[[") {
			if !strings.HasSuffix(line, "]]") {
				return nil, fmt.Errorf("bcl: TOML parse line %d: malformed array-of-tables header", lineNo+1)
			}
			path, err := parseTOMLKeyPath(strings.TrimSpace(line[2 : len(line)-2]))
			if err != nil {
				return nil, fmt.Errorf("bcl: TOML parse line %d: %w", lineNo+1, err)
			}
			parent, err := tomlEnsurePath(root, path[:len(path)-1])
			if err != nil {
				return nil, err
			}
			last := path[len(path)-1]
			entry := map[string]any{}
			switch existing := parent[last].(type) {
			case nil:
				parent[last] = []any{entry}
			case []any:
				parent[last] = append(existing, entry)
			default:
				return nil, fmt.Errorf("bcl: TOML parse line %d: %q is not an array of tables", lineNo+1, last)
			}
			current = entry
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("bcl: TOML parse line %d: malformed table header", lineNo+1)
			}
			path, err := parseTOMLKeyPath(strings.TrimSpace(line[1 : len(line)-1]))
			if err != nil {
				return nil, fmt.Errorf("bcl: TOML parse line %d: %w", lineNo+1, err)
			}
			current, err = tomlEnsurePath(root, path)
			if err != nil {
				return nil, err
			}
			continue
		}
		eq := tomlEqualsIndex(line)
		if eq < 0 {
			return nil, fmt.Errorf("bcl: TOML parse line %d: expected key = value", lineNo+1)
		}
		path, err := parseTOMLKeyPath(strings.TrimSpace(line[:eq]))
		if err != nil {
			return nil, fmt.Errorf("bcl: TOML parse line %d: %w", lineNo+1, err)
		}
		p := &tomlValueParser{s: strings.TrimSpace(line[eq+1:])}
		value, err := p.value()
		if err != nil {
			return nil, fmt.Errorf("bcl: TOML parse line %d: %w", lineNo+1, err)
		}
		p.skipSpace()
		if p.pos != len(p.s) {
			return nil, fmt.Errorf("bcl: TOML parse line %d: trailing characters after value", lineNo+1)
		}
		target, err := tomlEnsurePath(current, path[:len(path)-1])
		if err != nil {
			return nil, err
		}
		last := path[len(path)-1]
		if _, dup := target[last]; dup {
			return nil, fmt.Errorf("bcl: TOML parse line %d: duplicate key %q", lineNo+1, last)
		}
		target[last] = value
	}
	return root, nil
}

func stripTOMLComment(line string) string {
	inBasic, inLiteral := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if inBasic {
				i++
			}
		case '"':
			if !inLiteral {
				inBasic = !inBasic
			}
		case '\'':
			if !inBasic {
				inLiteral = !inLiteral
			}
		case '#':
			if !inBasic && !inLiteral {
				return line[:i]
			}
		}
	}
	return line
}

func tomlEqualsIndex(line string) int {
	inBasic, inLiteral := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if inBasic {
				i++
			}
		case '"':
			if !inLiteral {
				inBasic = !inBasic
			}
		case '\'':
			if !inBasic {
				inLiteral = !inLiteral
			}
		case '=':
			if !inBasic && !inLiteral {
				return i
			}
		}
	}
	return -1
}

func parseTOMLKeyPath(s string) ([]string, error) {
	var path []string
	for len(s) > 0 {
		s = strings.TrimSpace(s)
		if s == "" {
			break
		}
		if s[0] == '"' || s[0] == '\'' {
			p := &tomlValueParser{s: s}
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			str, _ := v.(string)
			path = append(path, str)
			s = strings.TrimSpace(s[p.pos:])
		} else {
			end := strings.IndexByte(s, '.')
			var part string
			if end < 0 {
				part, s = strings.TrimSpace(s), ""
			} else {
				part, s = strings.TrimSpace(s[:end]), s[end:]
			}
			if part == "" {
				return nil, fmt.Errorf("empty key in path")
			}
			path = append(path, part)
		}
		if strings.HasPrefix(s, ".") {
			s = s[1:]
		} else if s != "" {
			return nil, fmt.Errorf("expected '.' in key path near %q", s)
		}
	}
	if len(path) == 0 {
		return nil, fmt.Errorf("empty key path")
	}
	return path, nil
}

func tomlEnsurePath(root map[string]any, path []string) (map[string]any, error) {
	current := root
	for _, part := range path {
		switch next := current[part].(type) {
		case nil:
			child := map[string]any{}
			current[part] = child
			current = child
		case map[string]any:
			current = next
		case []any:
			if len(next) == 0 {
				return nil, fmt.Errorf("bcl: TOML parse: empty table array at %q", part)
			}
			last, ok := next[len(next)-1].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("bcl: TOML parse: %q is not a table", part)
			}
			current = last
		default:
			return nil, fmt.Errorf("bcl: TOML parse: key %q already holds a value", part)
		}
	}
	return current, nil
}

type tomlValueParser struct {
	s   string
	pos int
}

func (p *tomlValueParser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *tomlValueParser) value() (any, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return nil, fmt.Errorf("missing value")
	}
	switch p.s[p.pos] {
	case '"':
		return p.basicString()
	case '\'':
		end := strings.IndexByte(p.s[p.pos+1:], '\'')
		if end < 0 {
			return nil, fmt.Errorf("unterminated literal string")
		}
		str := p.s[p.pos+1 : p.pos+1+end]
		p.pos += end + 2
		return str, nil
	case '[':
		p.pos++
		var out []any
		for {
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == ']' {
				p.pos++
				if out == nil {
					out = []any{}
				}
				return out, nil
			}
			item, err := p.value()
			if err != nil {
				return nil, err
			}
			out = append(out, item)
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.s) && p.s[p.pos] == ']' {
				continue
			}
			return nil, fmt.Errorf("expected ',' or ']' in array")
		}
	case '{':
		p.pos++
		out := map[string]any{}
		for {
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == '}' {
				p.pos++
				return out, nil
			}
			// key = value, keys may be dotted
			rest := p.s[p.pos:]
			eq := tomlEqualsIndex(rest)
			if eq < 0 {
				return nil, fmt.Errorf("expected key = value in inline table")
			}
			path, err := parseTOMLKeyPath(strings.TrimSpace(rest[:eq]))
			if err != nil {
				return nil, err
			}
			p.pos += eq + 1
			val, err := p.value()
			if err != nil {
				return nil, err
			}
			target, err := tomlEnsurePath(out, path[:len(path)-1])
			if err != nil {
				return nil, err
			}
			target[path[len(path)-1]] = val
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.s) && p.s[p.pos] == '}' {
				continue
			}
			return nil, fmt.Errorf("expected ',' or '}' in inline table")
		}
	}
	// Bare token: bool, number or datetime.
	start := p.pos
	for p.pos < len(p.s) && !strings.ContainsRune(",]}#", rune(p.s[p.pos])) {
		p.pos++
	}
	token := strings.TrimSpace(p.s[start:p.pos])
	return parseTOMLScalar(token)
}

func (p *tomlValueParser) basicString() (any, error) {
	if strings.HasPrefix(p.s[p.pos:], `"""`) {
		end := strings.Index(p.s[p.pos+3:], `"""`)
		if end < 0 {
			return nil, fmt.Errorf("unterminated multiline string")
		}
		raw := p.s[p.pos+3 : p.pos+3+end]
		p.pos += end + 6
		return strconv.Unquote(`"` + strings.ReplaceAll(raw, `"`, `\"`) + `"`)
	}
	for i := p.pos + 1; i < len(p.s); i++ {
		if p.s[i] == '\\' {
			i++
			continue
		}
		if p.s[i] == '"' {
			raw := p.s[p.pos : i+1]
			p.pos = i + 1
			return strconv.Unquote(raw)
		}
	}
	return nil, fmt.Errorf("unterminated string")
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
	case "nan", "+nan", "-nan":
		return math.NaN(), nil
	}
	clean := strings.ReplaceAll(token, "_", "")
	if strings.HasPrefix(clean, "0x") || strings.HasPrefix(clean, "0o") || strings.HasPrefix(clean, "0b") {
		n, err := strconv.ParseInt(clean[2:], map[byte]int{'x': 16, 'o': 8, 'b': 2}[clean[1]], 64)
		if err != nil {
			return nil, fmt.Errorf("invalid integer %q", token)
		}
		return n, nil
	}
	if n, err := strconv.ParseInt(clean, 10, 64); err == nil {
		return n, nil
	}
	if f, err := strconv.ParseFloat(clean, 64); err == nil && strings.ContainsAny(clean, ".eE") {
		return f, nil
	}
	// Datetime / date / time: keep the normalized string form.
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02", "15:04:05"} {
		if _, err := time.Parse(layout, token); err == nil {
			return token, nil
		}
	}
	return nil, fmt.Errorf("invalid TOML value %q", token)
}

// ---------------------------------------------------------------------------
// YAML import (subset) and format conversion
// ---------------------------------------------------------------------------

// ParseYAML parses a practical YAML subset: indentation maps, lists,
// list-of-maps, flow collections, quoted/plain scalars, block scalars
// (| and >), comments and document markers. Anchors/aliases and tags are
// rejected with an error rather than silently misread.
func ParseYAML(data []byte) (any, error) {
	lines, err := yamlLines(string(data))
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, nil
	}
	p := &yamlParser{lines: lines}
	v, err := p.block(lines[0].indent)
	if err != nil {
		return nil, err
	}
	if p.pos != len(lines) {
		return nil, fmt.Errorf("bcl: YAML parse line %d: unexpected content", lines[p.pos].num)
	}
	return v, nil
}

type yamlLine struct {
	indent int
	text   string
	num    int
}

func yamlLines(src string) ([]yamlLine, error) {
	var out []yamlLine
	raw := strings.Split(src, "\n")
	for i := 0; i < len(raw); i++ {
		line := strings.TrimRight(raw[i], " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" || trimmed == "..." {
			continue
		}
		if strings.Contains(line, "\t") && len(line)-len(strings.TrimLeft(line, " \t")) > 0 {
			// Tabs in indentation are invalid YAML.
			lead := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			if strings.Contains(lead, "\t") {
				return nil, fmt.Errorf("bcl: YAML parse line %d: tab indentation is not supported", i+1)
			}
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		text := strings.TrimSpace(stripYAMLComment(line[indent:]))
		if text == "" {
			continue
		}
		out = append(out, yamlLine{indent: indent, text: text, num: i + 1})
	}
	return out, nil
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
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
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

type yamlParser struct {
	lines []yamlLine
	pos   int
}

func (p *yamlParser) block(indent int) (any, error) {
	if p.pos >= len(p.lines) {
		return nil, nil
	}
	line := p.lines[p.pos]
	if line.indent < indent {
		return nil, nil
	}
	if line.text == "-" || strings.HasPrefix(line.text, "- ") {
		return p.list(line.indent)
	}
	if _, _, ok := yamlSplitKey(line.text); ok {
		return p.mapping(line.indent)
	}
	// Plain scalar (possibly flow collection).
	p.pos++
	return parseYAMLScalarOrFlow(line.text, line.num)
}

func (p *yamlParser) mapping(indent int) (any, error) {
	out := map[string]any{}
	for p.pos < len(p.lines) {
		line := p.lines[p.pos]
		if line.indent != indent {
			break
		}
		key, rest, ok := yamlSplitKey(line.text)
		if !ok {
			break
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("bcl: YAML parse line %d: duplicate key %q", line.num, key)
		}
		p.pos++
		rest = strings.TrimSpace(rest)
		switch {
		case rest == "|" || rest == ">" || rest == "|-" || rest == ">-" || rest == "|+" || rest == ">+":
			out[key] = p.blockScalar(indent, rest[0] == '>')
		case rest != "":
			v, err := parseYAMLScalarOrFlow(rest, line.num)
			if err != nil {
				return nil, err
			}
			out[key] = v
		default:
			if p.pos < len(p.lines) && p.lines[p.pos].indent > indent {
				v, err := p.block(p.lines[p.pos].indent)
				if err != nil {
					return nil, err
				}
				out[key] = v
			} else if p.pos < len(p.lines) && p.lines[p.pos].indent == indent &&
				(p.lines[p.pos].text == "-" || strings.HasPrefix(p.lines[p.pos].text, "- ")) {
				// YAML allows the list under a key at the key's indent.
				v, err := p.list(indent)
				if err != nil {
					return nil, err
				}
				out[key] = v
			} else {
				out[key] = nil
			}
		}
	}
	return out, nil
}

func (p *yamlParser) list(indent int) (any, error) {
	var out []any
	for p.pos < len(p.lines) {
		line := p.lines[p.pos]
		if line.indent != indent || !(line.text == "-" || strings.HasPrefix(line.text, "- ")) {
			break
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line.text, "-"))
		p.pos++
		switch {
		case rest == "":
			if p.pos < len(p.lines) && p.lines[p.pos].indent > indent {
				v, err := p.block(p.lines[p.pos].indent)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			} else {
				out = append(out, nil)
			}
		case isYAMLMappingStart(rest):
			// "- key: value" opens a map whose following keys are indented
			// to align after "- ". Synthesize that map by rewinding one
			// virtual line.
			virtual := yamlLine{indent: indent + 2, text: rest, num: line.num}
			saved := p.lines
			restLines := append([]yamlLine{virtual}, saved[p.pos:]...)
			sub := &yamlParser{lines: restLines}
			v, err := sub.mapping(indent + 2)
			if err != nil {
				return nil, err
			}
			p.pos += sub.pos - 1
			out = append(out, v)
		default:
			v, err := parseYAMLScalarOrFlow(rest, line.num)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	}
	if out == nil {
		out = []any{}
	}
	return out, nil
}

func (p *yamlParser) blockScalar(parentIndent int, folded bool) string {
	var parts []string
	for p.pos < len(p.lines) && p.lines[p.pos].indent > parentIndent {
		parts = append(parts, p.lines[p.pos].text)
		p.pos++
	}
	if folded {
		return strings.Join(parts, " ") + "\n"
	}
	return strings.Join(parts, "\n") + "\n"
}

func isYAMLMappingStart(s string) bool {
	_, _, ok := yamlSplitKey(s)
	return ok
}

func yamlSplitKey(s string) (key, rest string, ok bool) {
	if s == "" || strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		return "", "", false
	}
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
		case ':':
			if inSingle || inDouble {
				continue
			}
			if i+1 == len(s) || s[i+1] == ' ' {
				rawKey := strings.TrimSpace(s[:i])
				if rawKey == "" {
					return "", "", false
				}
				if unq, err := strconv.Unquote(rawKey); err == nil {
					rawKey = unq
				} else if len(rawKey) >= 2 && rawKey[0] == '\'' && rawKey[len(rawKey)-1] == '\'' {
					rawKey = strings.ReplaceAll(rawKey[1:len(rawKey)-1], "''", "'")
				}
				return rawKey, strings.TrimSpace(s[i+1:]), true
			}
		}
	}
	return "", "", false
}

func parseYAMLScalarOrFlow(s string, lineNum int) (any, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*") || strings.HasPrefix(s, "!") {
		return nil, fmt.Errorf("bcl: YAML parse line %d: anchors, aliases and tags are not supported", lineNum)
	}
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		// Flow collections: translate YAML flow to JSON where possible by
		// quoting bare keys/words is fragile; support JSON-compatible flow
		// plus bare scalars via a small recursive parser.
		p := &yamlFlowParser{s: s}
		v, err := p.value()
		if err != nil {
			return nil, fmt.Errorf("bcl: YAML parse line %d: %w", lineNum, err)
		}
		p.skipSpace()
		if p.pos != len(p.s) {
			return nil, fmt.Errorf("bcl: YAML parse line %d: trailing characters in flow value", lineNum)
		}
		return v, nil
	}
	return parseYAMLScalarValue(s), nil
}

func parseYAMLScalarValue(s string) any {
	switch s {
	case "null", "~", "Null", "NULL", "":
		return nil
	case "true", "True", "TRUE":
		return true
	case "false", "False", "FALSE":
		return false
	case ".inf", "+.inf":
		return math.Inf(1)
	case "-.inf":
		return math.Inf(-1)
	case ".nan":
		return math.NaN()
	}
	if len(s) >= 2 && s[0] == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			return unq
		}
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	clean := strings.ReplaceAll(s, "_", "")
	if strings.HasPrefix(clean, "0x") {
		if n, err := strconv.ParseInt(clean[2:], 16, 64); err == nil {
			return n
		}
	}
	if strings.HasPrefix(clean, "0o") {
		if n, err := strconv.ParseInt(clean[2:], 8, 64); err == nil {
			return n
		}
	}
	if n, err := strconv.ParseInt(clean, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(clean, 64); err == nil && strings.ContainsAny(clean, ".eE") {
		return f
	}
	return s
}

type yamlFlowParser struct {
	s   string
	pos int
}

func (p *yamlFlowParser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *yamlFlowParser) value() (any, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return nil, fmt.Errorf("missing flow value")
	}
	switch p.s[p.pos] {
	case '[':
		p.pos++
		out := []any{}
		for {
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == ']' {
				p.pos++
				return out, nil
			}
			item, err := p.value()
			if err != nil {
				return nil, err
			}
			out = append(out, item)
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.s) && p.s[p.pos] == ']' {
				continue
			}
			return nil, fmt.Errorf("expected ',' or ']' in flow list")
		}
	case '{':
		p.pos++
		out := map[string]any{}
		for {
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == '}' {
				p.pos++
				return out, nil
			}
			keyVal, err := p.value()
			if err != nil {
				return nil, err
			}
			key, _ := keyVal.(string)
			p.skipSpace()
			if p.pos >= len(p.s) || p.s[p.pos] != ':' {
				return nil, fmt.Errorf("expected ':' in flow map")
			}
			p.pos++
			val, err := p.value()
			if err != nil {
				return nil, err
			}
			out[key] = val
			p.skipSpace()
			if p.pos < len(p.s) && p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.s) && p.s[p.pos] == '}' {
				continue
			}
			return nil, fmt.Errorf("expected ',' or '}' in flow map")
		}
	case '"', '\'':
		quote := p.s[p.pos]
		for i := p.pos + 1; i < len(p.s); i++ {
			if quote == '"' && p.s[i] == '\\' {
				i++
				continue
			}
			if p.s[i] == quote {
				raw := p.s[p.pos : i+1]
				p.pos = i + 1
				return parseYAMLScalarValue(raw), nil
			}
		}
		return nil, fmt.Errorf("unterminated flow string")
	}
	start := p.pos
	for p.pos < len(p.s) && !strings.ContainsRune(",]}:", rune(p.s[p.pos])) {
		p.pos++
	}
	return parseYAMLScalarValue(strings.TrimSpace(p.s[start:p.pos])), nil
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

func writeBCLInline(b *bytes.Buffer, v any, indent int) {
	switch x := v.(type) {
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
