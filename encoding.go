package bcl

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oarkflow/convert"
)

// Marshaler is implemented by types that encode themselves as a BCL value
// fragment (for example `"text"`, `42`, or `{ host "db" }`). It takes
// precedence over encoding.TextMarshaler.
type Marshaler interface {
	MarshalBCL() ([]byte, error)
}

// Unmarshaler is implemented by types that decode themselves from a BCL value
// fragment produced by Marshaler or by the normal encoder.
type Unmarshaler interface {
	UnmarshalBCL([]byte) error
}

func Marshal(v any) ([]byte, error) {
	return AppendMarshal(nil, v)
}

// AppendMarshal appends the BCL encoding of v to dst, reusing its capacity,
// and returns the extended slice.
func AppendMarshal(dst []byte, v any) ([]byte, error) {
	if m, ok := v.(Marshaler); ok {
		frag, err := m.MarshalBCL()
		if err != nil {
			return dst, err
		}
		dst = append(dst, frag...)
		if len(frag) == 0 || frag[len(frag)-1] != '\n' {
			dst = append(dst, '\n')
		}
		return dst, nil
	}
	if out, ok := appendSimpleStruct(dst, v); ok {
		return out, nil
	}
	b := bytes.NewBuffer(dst)
	if err := writeGoValue(b, reflect.ValueOf(v), 0, ""); err != nil {
		return dst, err
	}
	return b.Bytes(), nil
}

// appendExactFloat formats f with the shortest representation that round-trips
// exactly at the given bit size, always keeping a decimal point or exponent so
// the parser reads it back as a float.
func appendExactFloat(dst []byte, f float64, bits int) []byte {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		// BCL has no NaN/Inf literal; emit null rather than invalid syntax.
		// MarshalChecked reports this as an error instead.
		return append(dst, "null"...)
	}
	dst = strconv.AppendFloat(dst, f, 'g', -1, bits)
	// AppendFloat may produce e.g. "1e+20" (fine) or "2" (needs ".0").
	tail := dst
	for i := len(dst) - 1; i >= 0; i-- {
		if dst[i] == ' ' || dst[i] == '[' || dst[i] == ',' || dst[i] == '(' {
			tail = dst[i+1:]
			break
		}
	}
	if !bytes.ContainsAny(tail, ".eE") {
		dst = append(dst, '.', '0')
	}
	return dst
}

// MarshalChecked is Marshal but reports values BCL cannot represent exactly
// (NaN, +/-Inf) instead of encoding them as null.
func MarshalChecked(v any) ([]byte, error) {
	if err := checkRepresentable(reflect.ValueOf(v), 0); err != nil {
		return nil, err
	}
	return Marshal(v)
}

func checkRepresentable(rv reflect.Value, depth int) error {
	if depth > 512 {
		return fmt.Errorf("bcl: value nested too deeply to marshal")
	}
	rv = indirectValue(rv)
	if !rv.IsValid() {
		return nil
	}
	switch rv.Kind() {
	case reflect.Float32, reflect.Float64:
		if f := rv.Float(); math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("bcl: cannot marshal %v: BCL has no NaN/Inf literal", f)
		}
	case reflect.Struct:
		for i := 0; i < rv.NumField(); i++ {
			if rv.Type().Field(i).PkgPath == "" {
				if err := checkRepresentable(rv.Field(i), depth+1); err != nil {
					return err
				}
			}
		}
	case reflect.Map:
		for _, k := range rv.MapKeys() {
			if err := checkRepresentable(rv.MapIndex(k), depth+1); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			if err := checkRepresentable(rv.Index(i), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func Unmarshal(data []byte, v any) error {
	if u, ok := v.(Unmarshaler); ok {
		return u.UnmarshalBCL(data)
	}
	if unmarshalSimpleStruct(data, v) {
		return nil
	}
	return UnmarshalWithOptions(data, v, &Options{AllowEnv: true})
}

// DecodeOptions controls UnmarshalWithDecodeOptions and Decoder behaviour.
type DecodeOptions struct {
	// Strict rejects unknown fields/blocks, duplicate assignments in one
	// scope, type mismatches and numeric overflow instead of ignoring them.
	Strict bool
	// MaxBytes bounds input size; zero means no limit. Input larger than the
	// limit is an error, never silently truncated.
	MaxBytes int64
	// Options are the compiler options; nil uses AllowEnv defaults like
	// Unmarshal.
	Options *Options
}

// ErrInputTooLarge is returned when decode input exceeds DecodeOptions.MaxBytes.
var ErrInputTooLarge = errors.New("bcl: decode input exceeds size limit")

// UnmarshalStrict decodes like Unmarshal but rejects unknown fields,
// duplicate assignments, type mismatches and numeric overflow.
func UnmarshalStrict(data []byte, v any) error {
	return UnmarshalWithDecodeOptions(data, v, DecodeOptions{Strict: true})
}

func UnmarshalWithDecodeOptions(data []byte, v any, dopts DecodeOptions) error {
	if dopts.MaxBytes > 0 && int64(len(data)) > dopts.MaxBytes {
		return fmt.Errorf("%w: %d bytes > %d byte limit", ErrInputTooLarge, len(data), dopts.MaxBytes)
	}
	if u, ok := v.(Unmarshaler); ok {
		return u.UnmarshalBCL(data)
	}
	opts := dopts.Options
	if opts == nil {
		opts = &Options{AllowEnv: true}
	}
	if !dopts.Strict {
		if unmarshalSimpleStruct(data, v) {
			return nil
		}
		return UnmarshalWithOptions(data, v, opts)
	}
	doc, err := Parse(data)
	if err != nil {
		return err
	}
	if err := checkDuplicateAssignments(doc.Items, ""); err != nil {
		return err
	}
	n, err := Compile(doc, opts)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("bcl: Unmarshal target must be a non-nil pointer")
	}
	src := normalizedDecodeSource(n)
	return strictAssign(rv.Elem(), src, "")
}

func normalizedDecodeSource(n *Normalized) map[string]any {
	src := n.Body
	if len(n.Blocks) > 0 {
		src = make(map[string]any, len(n.Body)+1)
		for k, v := range n.Body {
			src[k] = v
		}
		src["$blocks"] = n.Blocks
	}
	return src
}

func checkDuplicateAssignments(nodes []Node, path string) error {
	seen := map[string]bool{}
	for _, node := range nodes {
		switch x := node.(type) {
		case *Assignment:
			if seen[x.Name] {
				return fmt.Errorf("bcl: strict decode: duplicate assignment %q%s", x.Name, pathSuffix(path))
			}
			seen[x.Name] = true
			if obj, ok := x.Value.(*Object); ok {
				if err := checkDuplicateAssignments(obj.Fields, joinDecodePath(path, x.Name)); err != nil {
					return err
				}
			}
			if list, ok := x.Value.(*List); ok {
				for _, item := range list.Items {
					if obj, ok := item.(*Object); ok {
						if err := checkDuplicateAssignments(obj.Fields, joinDecodePath(path, x.Name)); err != nil {
							return err
						}
					}
				}
			}
		case *Block:
			if err := checkDuplicateAssignments(x.Body, joinDecodePath(path, x.Type)); err != nil {
				return err
			}
		}
	}
	return nil
}

func pathSuffix(path string) string {
	if path == "" {
		return ""
	}
	return " in " + path
}

func joinDecodePath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// ErrSimpleUnmarshalUnsupported means the input or destination needs the full
// BCL compiler. UnmarshalSimple leaves the destination unchanged in this case.
var ErrSimpleUnmarshalUnsupported = errors.New("bcl: simple unmarshal does not support this input or destination")

// UnmarshalSimple decodes top-level string, bool, and signed integer literals
// into built-in struct fields without compiling a BCL document. It supports at
// most 16 assignments. Use Unmarshal for the full language.
func UnmarshalSimple(data []byte, v any) error {
	if unmarshalSimpleStruct(data, v) {
		return nil
	}
	return ErrSimpleUnmarshalUnsupported
}

func UnmarshalWithOptions(data []byte, v any, opts *Options) error {
	if u, ok := v.(Unmarshaler); ok {
		return u.UnmarshalBCL(data)
	}
	if opts == nil {
		opts = &Options{}
	}
	n, err := CompileBytes(data, opts)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("bcl: Unmarshal target must be a non-nil pointer")
	}
	return assignGoValue(rv.Elem(), normalizedDecodeSource(n))
}

type Encoder struct {
	w io.Writer
}

func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

func (e *Encoder) Encode(v any) error {
	b, err := Marshal(v)
	if err != nil {
		return err
	}
	_, err = e.w.Write(b)
	return err
}

type Decoder struct {
	r       io.Reader
	strict  bool
	maxSize int64
	opts    *Options
}

func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{r: r}
}

// NewDecoderWithOptions returns a Decoder with strict mode and/or a size
// limit. The limit is enforced while reading, so an endless stream cannot
// exhaust memory before Decode returns an error.
func NewDecoderWithOptions(r io.Reader, dopts DecodeOptions) *Decoder {
	return &Decoder{r: r, strict: dopts.Strict, maxSize: dopts.MaxBytes, opts: dopts.Options}
}

// DisallowUnknownFields makes Decode reject unknown fields, duplicate
// assignments, type mismatches and numeric overflow (like UnmarshalStrict).
func (d *Decoder) DisallowUnknownFields() { d.strict = true }

// SetMaxBytes bounds how many bytes Decode will read; zero means no limit.
func (d *Decoder) SetMaxBytes(n int64) { d.maxSize = n }

func (d *Decoder) Decode(v any) error {
	var b []byte
	var err error
	if d.maxSize > 0 {
		b, err = io.ReadAll(io.LimitReader(d.r, d.maxSize+1))
		if err == nil && int64(len(b)) > d.maxSize {
			return fmt.Errorf("%w: more than %d bytes", ErrInputTooLarge, d.maxSize)
		}
	} else {
		b, err = io.ReadAll(d.r)
	}
	if err != nil {
		return err
	}
	return UnmarshalWithDecodeOptions(b, v, DecodeOptions{Strict: d.strict, Options: d.opts})
}

func Encode(w io.Writer, v any) error { return NewEncoder(w).Encode(v) }
func Decode(r io.Reader, v any) error { return NewDecoder(r).Decode(v) }

func EncodeFile(path string, v any) error {
	b, err := Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0644)
}

func DecodeFile(path string, v any) error {
	return DecodeFileWithOptions(path, v, &Options{AllowEnv: true})
}

func DecodeFileWithOptions(path string, v any, opts *Options) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if opts == nil {
		opts = &Options{}
	}
	if opts.BaseDir == "" {
		opts.BaseDir = filepath.Dir(path)
	}
	return UnmarshalWithOptions(b, v, opts)
}

func writeGoValue(b *bytes.Buffer, rv reflect.Value, indent int, name string) error {
	if !rv.IsValid() {
		if name != "" {
			fmt.Fprintf(b, "%s%s null\n", pad(indent), name)
		}
		return nil
	}
	rv = indirectValue(rv)
	if !rv.IsValid() {
		if name != "" {
			fmt.Fprintf(b, "%s%s null\n", pad(indent), name)
		}
		return nil
	}
	if frag, ok, err := marshalerFragment(rv); ok {
		if err != nil {
			return err
		}
		if name != "" {
			fmt.Fprintf(b, "%s%s ", pad(indent), name)
		}
		b.Write(frag)
		if name != "" {
			b.WriteByte('\n')
		}
		return nil
	}
	{
		var bigBuf bytes.Buffer
		if writeBigNumber(&bigBuf, rv) {
			if name != "" {
				fmt.Fprintf(b, "%s%s ", pad(indent), name)
			}
			b.Write(bigBuf.Bytes())
			if name != "" {
				b.WriteByte('\n')
			}
			return nil
		}
	}
	if text, ok := textMarshaler(rv); ok {
		if name != "" {
			fmt.Fprintf(b, "%s%s ", pad(indent), name)
		}
		writeTextMarshaler(b, text)
		if name != "" {
			b.WriteByte('\n')
		}
		return nil
	}
	switch rv.Kind() {
	case reflect.Struct:
		if name != "" {
			fmt.Fprintf(b, "%s%s {\n", pad(indent), name)
			indent++
		}
		if err := writeStructFields(b, rv, indent); err != nil {
			return err
		}
		if name != "" {
			fmt.Fprintf(b, "%s}\n", pad(indent-1))
		}
	case reflect.Map:
		if handled, err := writeSpecialMapValue(b, rv, indent, name); err != nil {
			return err
		} else if handled {
			return nil
		}
		if name != "" {
			fmt.Fprintf(b, "%s%s {\n", pad(indent), name)
			indent++
		}
		for _, k := range sortedReflectMapKeys(rv) {
			key := fmt.Sprint(k.Interface())
			if isOperatorName(key) {
				return fmt.Errorf("bcl: cannot marshal map key %q: operator names are not valid BCL field names", key)
			}
			if err := writeGoValue(b, rv.MapIndex(k), indent, formatBCLName(key)); err != nil {
				return err
			}
		}
		if name != "" {
			fmt.Fprintf(b, "%s}\n", pad(indent-1))
		}
	case reflect.Slice, reflect.Array:
		if name != "" {
			fmt.Fprintf(b, "%s%s ", pad(indent), name)
		} else {
			b.WriteString(pad(indent))
		}
		writeInlineValue(b, rv, indent)
		b.WriteByte('\n')
		_ = rv
	default:
		fmt.Fprintf(b, "%s%s ", pad(indent), name)
		writeScalar(b, rv)
		b.WriteByte('\n')
	}
	return nil
}

func writeStructFields(b *bytes.Buffer, rv reflect.Value, indent int) error {
	rt := rv.Type()
	for i := 0; i < rv.NumField(); i++ {
		sf := rt.Field(i)
		if sf.PkgPath != "" {
			continue
		}
		tag := parseTag(sf.Tag.Get("bcl"))
		if tag.skip || tag.id {
			continue
		}
		fv := rv.Field(i)
		if tag.omitEmpty && isZero(fv) {
			continue
		}
		fieldName := tag.name
		if fieldName == "" {
			fieldName = lowerFirst(sf.Name)
		}
		if tag.inline {
			if err := writeGoValue(b, fv, indent, ""); err != nil {
				return err
			}
			continue
		}
		if tag.block {
			blockType := singularName(fieldName)
			if err := writeBlockValues(b, fv, indent, blockType); err != nil {
				return err
			}
			continue
		}
		if tag.sensitive {
			fmt.Fprintf(b, "%s%s sensitive(", pad(indent), fieldName)
			writeScalar(b, fv)
			b.WriteString(")\n")
			continue
		}
		if tag.ident {
			fmt.Fprintf(b, "%s%s %s\n", pad(indent), fieldName, identValue(fv))
			continue
		}
		if err := writeGoValue(b, fv, indent, fieldName); err != nil {
			return err
		}
	}
	return nil
}

func writeBlockValues(b *bytes.Buffer, rv reflect.Value, indent int, blockType string) error {
	rv = indirectValue(rv)
	if !rv.IsValid() {
		return nil
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			if err := writeBlockValue(b, rv.Index(i), indent, blockType); err != nil {
				return err
			}
			if i+1 < rv.Len() {
				b.WriteByte('\n')
			}
		}
	default:
		return writeBlockValue(b, rv, indent, blockType)
	}
	return nil
}

func writeBlockValue(b *bytes.Buffer, rv reflect.Value, indent int, blockType string) error {
	rv = indirectValue(rv)
	if !rv.IsValid() {
		return nil
	}
	id := blockStructID(rv)
	if id != "" {
		fmt.Fprintf(b, "%s%s %s {\n", pad(indent), blockType, quoteBCLString(id))
	} else {
		fmt.Fprintf(b, "%s%s {\n", pad(indent), blockType)
	}
	if rv.Kind() == reflect.Struct {
		if err := writeStructFields(b, rv, indent+1); err != nil {
			return err
		}
	} else {
		if err := writeGoValue(b, rv, indent+1, ""); err != nil {
			return err
		}
	}
	fmt.Fprintf(b, "%s}\n", pad(indent))
	return nil
}

func blockStructID(rv reflect.Value) string {
	rv = indirectValue(rv)
	if !rv.IsValid() || rv.Kind() != reflect.Struct {
		return ""
	}
	rt := rv.Type()
	for i := 0; i < rv.NumField(); i++ {
		sf := rt.Field(i)
		if sf.PkgPath != "" {
			continue
		}
		tag := parseTag(sf.Tag.Get("bcl"))
		if tag.id {
			return fmt.Sprint(indirectValue(rv.Field(i)).Interface())
		}
	}
	return ""
}

func writeInlineValue(b *bytes.Buffer, rv reflect.Value, indent int) {
	rv = indirectValue(rv)
	if !rv.IsValid() {
		b.WriteString("null")
		return
	}
	if frag, ok, err := marshalerFragment(rv); ok && err == nil {
		b.Write(frag)
		return
	}
	if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
		writeByteSlice(b, rv.Bytes())
		return
	}
	if text, ok := textMarshaler(rv); ok {
		writeTextMarshaler(b, text)
		return
	}
	switch rv.Kind() {
	case reflect.Struct:
		b.WriteString("{\n")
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
			fv := rv.Field(i)
			if tag.omitEmpty && isZero(fv) {
				continue
			}
			fieldName := tag.name
			if fieldName == "" {
				fieldName = lowerFirst(sf.Name)
			}
			if tag.inline {
				_ = writeGoValue(b, fv, indent+1, "")
				continue
			}
			if tag.sensitive {
				fmt.Fprintf(b, "%s%s sensitive(", pad(indent+1), fieldName)
				writeScalar(b, fv)
				b.WriteString(")\n")
				continue
			}
			_ = writeGoValue(b, fv, indent+1, fieldName)
		}
		b.WriteString(pad(indent))
		b.WriteByte('}')
	case reflect.Map:
		if handled, _ := writeSpecialMapValue(b, rv, indent, ""); handled {
			return
		}
		b.WriteString("{\n")
		for _, k := range sortedReflectMapKeys(rv) {
			_ = writeGoValue(b, rv.MapIndex(k), indent+1, formatBCLName(fmt.Sprint(k.Interface())))
		}
		b.WriteString(pad(indent))
		b.WriteByte('}')
	case reflect.Slice, reflect.Array:
		writeInlineList(b, rv, indent)
	default:
		writeScalar(b, rv)
	}
}

func writeInlineList(b *bytes.Buffer, rv reflect.Value, indent int) {
	if !hasCompositeListItem(rv) {
		b.WriteByte('[')
		for i := 0; i < rv.Len(); i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			writeInlineValue(b, rv.Index(i), indent)
		}
		b.WriteByte(']')
		return
	}
	b.WriteString("[\n")
	for i := 0; i < rv.Len(); i++ {
		b.WriteString(pad(indent + 1))
		writeInlineValue(b, rv.Index(i), indent+1)
		if i+1 < rv.Len() {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(pad(indent))
	b.WriteByte(']')
}

func writeSpecialMapValue(b *bytes.Buffer, rv reflect.Value, indent int, name string) (bool, error) {
	m, ok := reflectMapToStringAny(rv)
	if !ok {
		return false, nil
	}
	if _, ok := m["$call"]; !ok {
		if _, ok := m["$ref"]; !ok {
			if _, ok := m["$expr"]; !ok {
				return false, nil
			}
		}
	}
	// $expr/$ref/$call markers are emitted as raw BCL. Validate them so
	// Marshal never silently produces output that does not re-parse
	// (e.g. {"$expr": "!!!"} used to marshal to the literal text !!!).
	if err := validateSpecialMapValue(m); err != nil {
		return true, err
	}
	if name != "" {
		fmt.Fprintf(b, "%s%s ", pad(indent), name)
	}
	writeSpecialAnyValue(b, m, indent)
	if name != "" {
		b.WriteByte('\n')
	}
	return true, nil
}

func validateSpecialMapValue(m map[string]any) error {
	if call, ok := m["$call"]; ok {
		name, isStr := call.(string)
		if !isStr || !isBCLIdent(name) {
			return fmt.Errorf("bcl: cannot marshal $call %v: not a function name", call)
		}
		return nil
	}
	for _, key := range []string{"$ref", "$expr"} {
		v, ok := m[key]
		if !ok {
			continue
		}
		expr, isStr := v.(string)
		if !isStr || strings.TrimSpace(expr) == "" {
			return fmt.Errorf("bcl: cannot marshal %s %v: not an expression string", key, v)
		}
		if _, err := CompileExpression(expr); err != nil {
			return fmt.Errorf("bcl: cannot marshal %s %q: %w", key, expr, err)
		}
		return nil
	}
	return nil
}

func writeSpecialAnyValue(b *bytes.Buffer, m map[string]any, indent int) {
	if call, ok := m["$call"].(string); ok {
		b.WriteString(call)
		b.WriteByte('(')
		for i, arg := range listFromAny(m["args"]) {
			if i > 0 {
				b.WriteString(", ")
			}
			writeInlineValue(b, reflect.ValueOf(arg), indent)
		}
		b.WriteByte(')')
		return
	}
	if ref, ok := m["$ref"].(string); ok {
		b.WriteString(ref)
		return
	}
	if expr, ok := m["$expr"].(string); ok {
		b.WriteString(expr)
		return
	}
}

func reflectMapToStringAny(rv reflect.Value) (map[string]any, bool) {
	rv = indirectValue(rv)
	if !rv.IsValid() || rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	m := make(map[string]any, rv.Len())
	for _, key := range rv.MapKeys() {
		m[key.String()] = rv.MapIndex(key).Interface()
	}
	return m, true
}

func hasCompositeListItem(rv reflect.Value) bool {
	for i := 0; i < rv.Len(); i++ {
		item := indirectValue(rv.Index(i))
		if !item.IsValid() {
			continue
		}
		switch item.Kind() {
		case reflect.Struct, reflect.Map:
			return true
		}
	}
	return false
}

func writeScalar(b *bytes.Buffer, rv reflect.Value) {
	rv = indirectValue(rv)
	if !rv.IsValid() {
		b.WriteString("null")
		return
	}
	if frag, ok, err := marshalerFragment(rv); ok && err == nil {
		b.Write(frag)
		return
	}
	if writeBigNumber(b, rv) {
		return
	}
	if rv.Type() == durationType {
		b.WriteString(quoteBCLString(time.Duration(rv.Int()).String()))
		return
	}
	if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
		writeByteSlice(b, rv.Bytes())
		return
	}
	if text, ok := textMarshaler(rv); ok {
		writeTextMarshaler(b, text)
		return
	}
	switch rv.Kind() {
	case reflect.String:
		b.WriteString(quoteBCLString(rv.String()))
	case reflect.Bool:
		b.WriteString(strconv.FormatBool(rv.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		var buf [20]byte
		b.Write(strconv.AppendInt(buf[:0], rv.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		var buf [20]byte
		b.Write(strconv.AppendUint(buf[:0], rv.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		b.Write(appendExactFloat(nil, rv.Float(), rv.Type().Bits()))
	default:
		j, _ := json.Marshal(rv.Interface())
		b.Write(j)
	}
}

func indirectValue(rv reflect.Value) reflect.Value {
	for rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface) {
		if rv.IsNil() {
			return reflect.Value{}
		}
		rv = rv.Elem()
	}
	return rv
}

func textMarshaler(rv reflect.Value) (encoding.TextMarshaler, bool) {
	if !rv.IsValid() {
		return nil, false
	}
	if rv.CanInterface() {
		if text, ok := rv.Interface().(encoding.TextMarshaler); ok {
			return text, true
		}
	}
	if rv.CanAddr() {
		if text, ok := rv.Addr().Interface().(encoding.TextMarshaler); ok {
			return text, true
		}
	}
	return nil, false
}

func writeTextMarshaler(b *bytes.Buffer, text encoding.TextMarshaler) {
	raw, err := text.MarshalText()
	if err != nil {
		b.WriteString("null")
		return
	}
	b.WriteString(quoteBCLString(string(raw)))
}

type tagInfo struct {
	name      string
	skip      bool
	inline    bool
	omitEmpty bool
	sensitive bool
	block     bool
	id        bool
	ident     bool
}

func parseTag(s string) tagInfo {
	if s == "-" {
		return tagInfo{skip: true}
	}
	parts := strings.Split(s, ",")
	t := tagInfo{name: parts[0]}
	for _, p := range parts[1:] {
		switch p {
		case "inline":
			t.inline = true
		case "omitempty":
			t.omitEmpty = true
		case "sensitive":
			t.sensitive = true
		case "block":
			t.block = true
		case "id":
			t.id = true
		case "ident":
			t.ident = true
		}
	}
	return t
}

func identValue(rv reflect.Value) string {
	rv = indirectValue(rv)
	if !rv.IsValid() {
		return "null"
	}
	s := fmt.Sprint(rv.Interface())
	if isBCLIdent(s) {
		return s
	}
	return quoteBCLString(s)
}

func parseJSONName(s string) string {
	if s == "" || s == "-" {
		return ""
	}
	if i := strings.IndexByte(s, ','); i >= 0 {
		return s[:i]
	}
	return s
}

func assignGoValue(dst reflect.Value, src any) error {
	if !dst.CanSet() {
		return nil
	}
	if dst.Kind() == reflect.Pointer {
		if src == nil {
			dst.SetZero()
			return nil
		}
		if dst.IsNil() {
			dst.Set(reflect.New(dst.Type().Elem()))
		}
		return assignGoValue(dst.Elem(), src)
	}
	if src == nil {
		dst.SetZero()
		return nil
	}
	if dst.CanAddr() {
		if u, ok := dst.Addr().Interface().(Unmarshaler); ok {
			frag, err := marshalAnyFragment(src)
			if err != nil {
				return err
			}
			return u.UnmarshalBCL(frag)
		}
	}
	if assignBigNumber(dst, src) {
		return nil
	}
	if dst.Type() == durationType {
		if d, ok := parseDurationValue(src); ok {
			dst.SetInt(int64(d))
			return nil
		}
	}
	if dst.Kind() == reflect.Slice && dst.Type().Elem().Kind() == reflect.Uint8 {
		if str, ok := unwrapTypedScalar(src).(string); ok {
			dst.Set(reflect.ValueOf([]byte(str)).Convert(dst.Type()))
			return nil
		}
	}
	if text, ok := textUnmarshaler(dst); ok {
		return text.UnmarshalText([]byte(fmt.Sprint(unwrapTypedScalar(src))))
	}
	switch dst.Kind() {
	case reflect.Struct:
		m, ok := src.(map[string]any)
		if !ok {
			return nil
		}
		rt := dst.Type()
		for i := 0; i < dst.NumField(); i++ {
			sf := rt.Field(i)
			if sf.PkgPath != "" {
				continue
			}
			tag := parseTag(sf.Tag.Get("bcl"))
			if tag.skip {
				continue
			}
			if tag.id {
				if value, ok := m["$id"]; ok {
					if err := assignGoValue(dst.Field(i), value); err != nil {
						return err
					}
				}
				continue
			}
			if tag.inline {
				if err := assignGoValue(dst.Field(i), src); err != nil {
					return err
				}
				continue
			}
			name := tag.name
			if name == "" {
				name = parseJSONName(sf.Tag.Get("json"))
			}
			if name == "" {
				name = lowerFirst(sf.Name)
			}
			if tag.block {
				if err := assignGoValue(dst.Field(i), blockValues(m, name)); err != nil {
					return err
				}
				continue
			}
			if value, ok := m[name]; ok {
				if err := assignGoValue(dst.Field(i), value); err != nil {
					return err
				}
			}
		}
	case reflect.Map:
		m, ok := src.(map[string]any)
		if !ok {
			return nil
		}
		if dst.IsNil() {
			dst.Set(reflect.MakeMapWithSize(dst.Type(), len(m)))
		}
		for k, v := range m {
			key := reflect.New(dst.Type().Key()).Elem()
			if err := assignGoValue(key, k); err != nil {
				return err
			}
			val := reflect.New(dst.Type().Elem()).Elem()
			if err := assignGoValue(val, v); err != nil {
				return err
			}
			dst.SetMapIndex(key, val)
		}
	case reflect.Slice:
		xs, ok := src.([]any)
		if !ok {
			return nil
		}
		out := reflect.MakeSlice(dst.Type(), len(xs), len(xs))
		for i, item := range xs {
			if err := assignGoValue(out.Index(i), item); err != nil {
				return err
			}
		}
		dst.Set(out)
	case reflect.String:
		src = unwrapTypedScalar(src)
		dst.SetString(fmt.Sprint(src))
	case reflect.Bool:
		src = unwrapTypedScalar(src)
		if v, ok := src.(bool); ok {
			dst.SetBool(v)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		src = unwrapTypedScalar(src)
		if n, ok := numericInt(src); ok {
			dst.SetInt(n)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		src = unwrapTypedScalar(src)
		if n, ok := numericInt(src); ok && n >= 0 {
			dst.SetUint(uint64(n))
		}
	case reflect.Float32, reflect.Float64:
		src = unwrapTypedScalar(src)
		if n, ok := numericFloat(src); ok {
			dst.SetFloat(n)
		}
	case reflect.Interface:
		dst.Set(reflect.ValueOf(src))
	}
	return nil
}

func blockValues(m map[string]any, name string) []any {
	var out []any
	if blocks, ok := m["$blocks"].([]map[string]any); ok {
		for _, block := range blocks {
			if sameCollectionName(name, stringValue(block["type"])) {
				out = append(out, blockBodyWithID(block))
			}
		}
	}
	if blocks, ok := m["$blocks"].([]any); ok {
		for _, item := range blocks {
			block := mapFromAny(item)
			if sameCollectionName(name, stringValue(block["type"])) {
				out = append(out, blockBodyWithID(block))
			}
		}
	}
	for key, v := range m {
		if !sameCollectionName(name, key) {
			continue
		}
		for _, block := range listFromAny(v) {
			out = append(out, blockBodyWithID(mapFromAny(block)))
		}
	}
	return out
}

func mapFromAny(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func listFromAny(v any) []any {
	if xs, ok := v.([]any); ok {
		return xs
	}
	if m, ok := v.(map[string]any); ok {
		return []any{m}
	}
	if xs, ok := v.([]map[string]any); ok {
		out := make([]any, 0, len(xs))
		for _, x := range xs {
			out = append(out, x)
		}
		return out
	}
	return nil
}

func blockBodyWithID(block map[string]any) map[string]any {
	body := mapFromAny(block["body"])
	if body == nil {
		body = block
	}
	out := make(map[string]any, len(body)+1)
	for k, v := range body {
		if k == "type" || k == "body" {
			continue
		}
		out[k] = v
	}
	if id, ok := block["id"]; ok {
		out["$id"] = id
	}
	return out
}

func textUnmarshaler(dst reflect.Value) (encoding.TextUnmarshaler, bool) {
	if !dst.CanAddr() {
		return nil, false
	}
	text, ok := dst.Addr().Interface().(encoding.TextUnmarshaler)
	return text, ok
}

func unwrapTypedScalar(v any) any {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return v
	}
	for k, x := range m {
		if strings.HasPrefix(k, "$") {
			return x
		}
	}
	return v
}

func numericInt(v any) (int64, bool) {
	i, err := convert.ToInt64(v)
	return i, err == nil
}

func numericFloat(v any) (float64, bool) {
	f, err := convert.ToFloat64(v)
	return f, err == nil
}

func isZero(v reflect.Value) bool {
	return v.IsZero()
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func pad(n int) string {
	return strings.Repeat("  ", n)
}

func sortedReflectMapKeys(rv reflect.Value) []reflect.Value {
	keys := rv.MapKeys()
	sort.Slice(keys, func(i, j int) bool {
		return fmt.Sprint(keys[i].Interface()) < fmt.Sprint(keys[j].Interface())
	})
	return keys
}

func formatBCLName(s string) string {
	if isBCLIdent(s) {
		return s
	}
	return quoteBCLString(s)
}

func isBCLIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !isIdentStart(r) {
				return false
			}
			continue
		}
		if !(isIdentPart(r) || r == '*' || r == ':' || r == '-' || r == '/') {
			return false
		}
	}
	return true
}

var durationType = reflect.TypeOf(time.Duration(0))

func marshalerFragment(rv reflect.Value) ([]byte, bool, error) {
	if !rv.IsValid() {
		return nil, false, nil
	}
	if rv.CanInterface() {
		if m, ok := rv.Interface().(Marshaler); ok {
			frag, err := m.MarshalBCL()
			return bytes.TrimSpace(frag), true, err
		}
	}
	if rv.CanAddr() {
		if m, ok := rv.Addr().Interface().(Marshaler); ok {
			frag, err := m.MarshalBCL()
			return bytes.TrimSpace(frag), true, err
		}
	}
	return nil, false, nil
}

func marshalAnyFragment(src any) ([]byte, error) {
	switch src.(type) {
	case map[string]any, []any:
		var b bytes.Buffer
		writeInlineValue(&b, reflect.ValueOf(src), 0)
		return b.Bytes(), nil
	default:
		out, err := Marshal(src)
		return bytes.TrimSpace(out), err
	}
}

func writeByteSlice(b *bytes.Buffer, data []byte) {
	if utf8.Valid(data) {
		b.WriteString(quoteBCLString(string(data)))
		return
	}
	// Non-UTF-8 bytes round-trip as a list of byte values.
	b.WriteByte('[')
	for i, c := range data {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Itoa(int(c)))
	}
	b.WriteByte(']')
}

func writeBigNumber(b *bytes.Buffer, rv reflect.Value) bool {
	switch rv.Type() {
	case reflect.TypeOf(big.Int{}):
		v := rv.Interface().(big.Int)
		if v.IsInt64() {
			b.WriteString(v.String())
		} else {
			// Beyond int64 the parser has no exact integer literal;
			// a quoted exact decimal round-trips through assignBigNumber.
			b.WriteString(quoteBCLString(v.String()))
		}
		return true
	case reflect.TypeOf(big.Float{}):
		// Quoted so decoding into big.Float stays exact instead of
		// passing through float64.
		v := rv.Interface().(big.Float)
		b.WriteString(quoteBCLString(v.Text('g', -1)))
		return true
	case reflect.TypeOf(big.Rat{}):
		v := rv.Interface().(big.Rat)
		if s, ok := terminatingDecimal(&v); ok {
			b.WriteString(quoteBCLString(s))
		} else {
			b.WriteString(quoteBCLString(v.RatString()))
		}
		return true
	}
	return false
}

func terminatingDecimal(r *big.Rat) (string, bool) {
	den := new(big.Int).Set(r.Denom())
	two, five := big.NewInt(2), big.NewInt(5)
	rem := new(big.Int)
	places := 0
	for _, prime := range []*big.Int{two, five} {
		count := 0
		for {
			q, m := new(big.Int).QuoRem(den, prime, rem)
			if m.Sign() != 0 {
				break
			}
			den = q
			count++
		}
		if count > places {
			places = count
		}
	}
	if den.Cmp(big.NewInt(1)) != 0 {
		return "", false
	}
	return r.FloatString(places), true
}

func assignBigNumber(dst reflect.Value, src any) bool {
	if !dst.CanAddr() {
		return false
	}
	text := fmt.Sprint(unwrapTypedScalar(src))
	switch dst.Type() {
	case reflect.TypeOf(big.Int{}):
		_, ok := dst.Addr().Interface().(*big.Int).SetString(text, 10)
		return ok
	case reflect.TypeOf(big.Float{}):
		_, _, err := dst.Addr().Interface().(*big.Float).Parse(text, 10)
		return err == nil
	case reflect.TypeOf(big.Rat{}):
		_, ok := dst.Addr().Interface().(*big.Rat).SetString(text)
		return ok
	}
	return false
}

func parseDurationValue(src any) (time.Duration, bool) {
	switch x := unwrapTypedScalar(src).(type) {
	case string:
		d, err := time.ParseDuration(x)
		return d, err == nil
	case int64:
		return time.Duration(x), true
	case int:
		return time.Duration(x), true
	case float64:
		return time.Duration(x), true
	}
	return 0, false
}

// metadataBlockTypes are declaration blocks that strict decoding ignores
// rather than reporting as unknown fields.
var metadataBlockTypes = map[string]bool{
	"bcl": true, "schema": true, "test": true, "test_matrix": true,
	"policy": true, "rule_set": true, "decision_table": true,
	"decision_schema": true, "ranking": true, "dataset": true, "gate": true,
	"decision_bundle": true, "decision_release": true,
	"reason_code_catalog": true, "rule_template": true, "action": true,
	"governance": true, "module": true, "profile": true, "namespace": true,
	"predicate": true, "set": true, "overlay": true, "scorecard": true,
}

func strictAssign(dst reflect.Value, src any, path string) error {
	if !dst.CanSet() {
		return fmt.Errorf("bcl: strict decode: cannot set %s", pathOrRoot(path))
	}
	if dst.Kind() == reflect.Pointer {
		if src == nil {
			dst.SetZero()
			return nil
		}
		if dst.IsNil() {
			dst.Set(reflect.New(dst.Type().Elem()))
		}
		return strictAssign(dst.Elem(), src, path)
	}
	if src == nil {
		dst.SetZero()
		return nil
	}
	if dst.CanAddr() {
		if u, ok := dst.Addr().Interface().(Unmarshaler); ok {
			frag, err := marshalAnyFragment(src)
			if err != nil {
				return err
			}
			return u.UnmarshalBCL(frag)
		}
	}
	if dst.Type() == reflect.TypeOf(big.Int{}) || dst.Type() == reflect.TypeOf(big.Float{}) || dst.Type() == reflect.TypeOf(big.Rat{}) {
		if assignBigNumber(dst, src) {
			return nil
		}
		return strictTypeError(path, dst.Type(), src)
	}
	if dst.Type() == durationType {
		if d, ok := parseDurationValue(src); ok {
			dst.SetInt(int64(d))
			return nil
		}
		return strictTypeError(path, dst.Type(), src)
	}
	if dst.Kind() == reflect.Slice && dst.Type().Elem().Kind() == reflect.Uint8 {
		if str, ok := unwrapTypedScalar(src).(string); ok {
			dst.Set(reflect.ValueOf([]byte(str)).Convert(dst.Type()))
			return nil
		}
	}
	if text, ok := textUnmarshaler(dst); ok {
		str, ok := unwrapTypedScalar(src).(string)
		if !ok {
			return strictTypeError(path, dst.Type(), src)
		}
		return text.UnmarshalText([]byte(str))
	}
	switch dst.Kind() {
	case reflect.Struct:
		m, ok := src.(map[string]any)
		if !ok {
			return strictTypeError(path, dst.Type(), src)
		}
		consumed := map[string]bool{}
		rt := dst.Type()
		for i := 0; i < dst.NumField(); i++ {
			sf := rt.Field(i)
			if sf.PkgPath != "" {
				continue
			}
			tag := parseTag(sf.Tag.Get("bcl"))
			if tag.skip {
				continue
			}
			if tag.id {
				consumed["$id"] = true
				if value, ok := m["$id"]; ok {
					if err := strictAssign(dst.Field(i), value, joinDecodePath(path, "$id")); err != nil {
						return err
					}
				}
				continue
			}
			if tag.inline {
				if err := strictAssign(dst.Field(i), src, path); err != nil {
					return err
				}
				for k := range m {
					consumed[k] = true
				}
				continue
			}
			name := tag.name
			if name == "" {
				name = parseJSONName(sf.Tag.Get("json"))
			}
			if name == "" {
				name = lowerFirst(sf.Name)
			}
			if tag.block {
				consumed["$blocks"] = true
				consumed[name] = true
				if err := strictAssign(dst.Field(i), blockValues(m, name), joinDecodePath(path, name)); err != nil {
					return err
				}
				continue
			}
			consumed[name] = true
			if value, ok := m[name]; ok {
				if err := strictAssign(dst.Field(i), value, joinDecodePath(path, name)); err != nil {
					return err
				}
			}
		}
		for key := range m {
			if consumed[key] {
				continue
			}
			if key == "$blocks" {
				if err := strictUnknownBlocks(m, dst, path); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("bcl: strict decode: unknown field %q", joinDecodePath(path, key))
		}
		return nil
	case reflect.Map:
		m, ok := src.(map[string]any)
		if !ok {
			return strictTypeError(path, dst.Type(), src)
		}
		out := reflect.MakeMapWithSize(dst.Type(), len(m))
		for k, v := range m {
			key := reflect.New(dst.Type().Key()).Elem()
			if err := strictAssign(key, k, path); err != nil {
				return err
			}
			val := reflect.New(dst.Type().Elem()).Elem()
			if err := strictAssign(val, v, joinDecodePath(path, k)); err != nil {
				return err
			}
			out.SetMapIndex(key, val)
		}
		dst.Set(out)
		return nil
	case reflect.Slice, reflect.Array:
		xs, ok := src.([]any)
		if !ok {
			if single, ok := src.([]map[string]any); ok {
				xs = make([]any, len(single))
				for i, item := range single {
					xs[i] = item
				}
			} else {
				return strictTypeError(path, dst.Type(), src)
			}
		}
		if dst.Kind() == reflect.Array && len(xs) != dst.Len() {
			return fmt.Errorf("bcl: strict decode: %s: array length %d does not match %d values", pathOrRoot(path), dst.Len(), len(xs))
		}
		out := reflect.MakeSlice(reflect.SliceOf(dst.Type().Elem()), len(xs), len(xs))
		for i, item := range xs {
			if err := strictAssign(out.Index(i), item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		if dst.Kind() == reflect.Array {
			reflect.Copy(dst, out)
		} else {
			dst.Set(out.Convert(dst.Type()))
		}
		return nil
	case reflect.String:
		str, ok := unwrapTypedScalar(src).(string)
		if !ok {
			return strictTypeError(path, dst.Type(), src)
		}
		dst.SetString(str)
		return nil
	case reflect.Bool:
		v, ok := unwrapTypedScalar(src).(bool)
		if !ok {
			return strictTypeError(path, dst.Type(), src)
		}
		dst.SetBool(v)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strictInt(src, path)
		if err != nil {
			return err
		}
		if dst.OverflowInt(n) {
			return fmt.Errorf("bcl: strict decode: %s: %d overflows %s", pathOrRoot(path), n, dst.Type())
		}
		dst.SetInt(n)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strictInt(src, path)
		if err != nil {
			return err
		}
		if n < 0 || dst.OverflowUint(uint64(n)) {
			return fmt.Errorf("bcl: strict decode: %s: %d overflows %s", pathOrRoot(path), n, dst.Type())
		}
		dst.SetUint(uint64(n))
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := strictFloat(src, path)
		if err != nil {
			return err
		}
		if dst.OverflowFloat(f) {
			return fmt.Errorf("bcl: strict decode: %s: %v overflows %s", pathOrRoot(path), f, dst.Type())
		}
		dst.SetFloat(f)
		return nil
	case reflect.Interface:
		dst.Set(reflect.ValueOf(src))
		return nil
	}
	return strictTypeError(path, dst.Type(), src)
}

func strictUnknownBlocks(m map[string]any, dst reflect.Value, path string) error {
	known := map[string]bool{}
	rt := dst.Type()
	for i := 0; i < dst.NumField(); i++ {
		sf := rt.Field(i)
		if sf.PkgPath != "" {
			continue
		}
		tag := parseTag(sf.Tag.Get("bcl"))
		if tag.block {
			name := tag.name
			if name == "" {
				name = lowerFirst(sf.Name)
			}
			known[name] = true
		}
	}
	for _, item := range listFromAny(m["$blocks"]) {
		block := mapFromAny(item)
		typ := stringValue(block["type"])
		if metadataBlockTypes[typ] {
			continue
		}
		matched := false
		for name := range known {
			if sameCollectionName(name, typ) {
				matched = true
			}
		}
		if !matched {
			return fmt.Errorf("bcl: strict decode: unknown block %q", joinDecodePath(path, typ))
		}
	}
	return nil
}

func strictInt(src any, path string) (int64, error) {
	switch x := unwrapTypedScalar(src).(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case float64:
		if x != math.Trunc(x) || x > math.MaxInt64 || x < math.MinInt64 {
			return 0, fmt.Errorf("bcl: strict decode: %s: %v is not an integer in int64 range", pathOrRoot(path), x)
		}
		return int64(x), nil
	case json.Number:
		return x.Int64()
	}
	return 0, strictTypeError(path, reflect.TypeOf(int64(0)), src)
}

func strictFloat(src any, path string) (float64, error) {
	switch x := unwrapTypedScalar(src).(type) {
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
	case json.Number:
		return x.Float64()
	}
	return 0, strictTypeError(path, reflect.TypeOf(float64(0)), src)
}

func strictTypeError(path string, typ reflect.Type, src any) error {
	return fmt.Errorf("bcl: strict decode: %s: cannot decode %T into %s", pathOrRoot(path), src, typ)
}

func pathOrRoot(path string) string {
	if path == "" {
		return "<root>"
	}
	return path
}
