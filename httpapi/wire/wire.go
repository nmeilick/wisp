// Package wire holds the HTTP conventions that the server in package httpapi and the client in package client share:
// header names, content types, and the mapping between query strings and the api request types.
//
// Query members map one to one to the Go type's JSON members (docs/api.md section 4): booleans as true or false,
// lists as repeated parameters, meta pairs as meta.KEY=VALUE, and a screen region as region=row,col,rows,cols.
package wire

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// Header and media type names.
const (
	// HeaderToken carries every token after the first, which travels as "Authorization: Bearer <token>".
	HeaderToken = "Wisp-Token"
	// ContentJSON is the media type of request and response bodies.
	ContentJSON = "application/json"
	// ContentMergePatch is the media type of PATCH bodies (RFC 7396).
	ContentMergePatch = "application/merge-patch+json"
)

// FramesParam is the query parameter of stream URLs that lists the optional frame types a client understands.
const FramesParam = "frames"

// metaPrefix starts query parameters that carry meta pairs.
const metaPrefix = "meta."

// EncodeQuery turns a request value (a struct of the api package, such as api.ViewSpec) into query parameters.
// Members with zero values are left out, as in the JSON encoding.
func EncodeQuery(v any) (url.Values, error) {
	data, err := api.Encode(v)
	if err != nil {
		return nil, err
	}
	var members map[string]jsontext.Value
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, fmt.Errorf("wire: %T does not encode as a JSON object", v)
	}
	q := url.Values{}
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		val := members[name]
		switch val.Kind() {
		case '{':
			if err := encodeObject(q, name, val); err != nil {
				return nil, err
			}
		case '[':
			var items []jsontext.Value
			if err := json.Unmarshal(val, &items); err != nil {
				return nil, err
			}
			for _, it := range items {
				s, err := scalar(it)
				if err != nil {
					return nil, fmt.Errorf("wire: member %s: %w", name, err)
				}
				q.Add(name, s)
			}
		default:
			s, err := scalar(val)
			if err != nil {
				return nil, fmt.Errorf("wire: member %s: %w", name, err)
			}
			q.Set(name, s)
		}
	}
	return q, nil
}

func encodeObject(q url.Values, name string, val jsontext.Value) error {
	switch name {
	case "meta":
		var m map[string]string
		if err := json.Unmarshal(val, &m); err != nil {
			return err
		}
		for k, v := range m {
			q.Set(metaPrefix+k, v)
		}
		return nil
	case "region":
		var r api.Region
		if err := json.Unmarshal(val, &r); err != nil {
			return err
		}
		q.Set(name, fmt.Sprintf("%d,%d,%d,%d", r.Row, r.Col, r.Rows, r.Cols))
		return nil
	case "colors":
		var c map[string]jsontext.Value
		if err := json.Unmarshal(val, &c); err != nil {
			return err
		}
		var parts [2]string
		for i, k := range []string{"fg", "bg"} {
			if v, ok := c[k]; ok {
				s, err := scalar(v)
				if err != nil {
					return fmt.Errorf("wire: member %s.%s: %w", name, k, err)
				}
				parts[i] = s
			}
		}
		q.Set(name, parts[0]+","+parts[1])
		return nil
	}
	return fmt.Errorf("wire: member %s is an object, which a query cannot carry", name)
}

func scalar(v jsontext.Value) (string, error) {
	switch v.Kind() {
	case '"':
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return "", err
		}
		return s, nil
	case '0', 't', 'f':
		return string(v), nil
	}
	return "", fmt.Errorf("a JSON %s cannot travel in a query", v.Kind())
}

// DecodeQuery fills v (a pointer to a struct of the api package) from query parameters, as strictly as a JSON body:
// unknown parameters, repeated parameters for single members, and malformed values fail with a bad_request
// *api.Error whose Field names the parameter. Parameters named in skip are ignored, for those the caller reads
// itself.
func DecodeQuery(q url.Values, v any, skip ...string) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("wire: DecodeQuery needs a pointer to a struct, not %T", v)
	}
	fields := map[string]reflect.Type{}
	collectFields(rv.Elem().Type(), fields)

	var b strings.Builder
	b.WriteByte('{')
	first := true
	add := func(name string, raw []byte) {
		if !first {
			b.WriteByte(',')
		}
		first = false
		key, _ := jsontext.AppendQuote(nil, name)
		b.Write(key)
		b.WriteByte(':')
		b.Write(raw)
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	meta := map[string]string{}
	for _, k := range keys {
		if contains(skip, k) {
			continue
		}
		vals := q[k]
		if mk, ok := strings.CutPrefix(k, metaPrefix); ok {
			if _, has := fields["meta"]; has {
				if len(vals) != 1 {
					return api.Invalid(k, "give a meta pair once")
				}
				if !utf8.ValidString(k) || !utf8.ValidString(vals[0]) {
					return api.Invalid(k, "a meta pair must be valid UTF-8")
				}
				meta[mk] = vals[0]
				continue
			}
		}
		t, ok := fields[k]
		if !ok || k == "meta" {
			return api.Invalid(k, "unknown parameter")
		}
		raw, err := queryValue(k, t, vals)
		if err != nil {
			return err
		}
		add(k, raw)
	}
	if len(meta) > 0 {
		raw, err := json.Marshal(meta, json.Deterministic(true))
		if err != nil {
			return err
		}
		add("meta", raw)
	}
	b.WriteByte('}')
	return api.Decode([]byte(b.String()), v)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// collectFields maps the JSON member names of a struct type, including inlined ones, to their Go types.
func collectFields(t reflect.Type, out map[string]reflect.Type) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		inline := strings.Contains(","+opts+",", ",inline,")
		if inline || (f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct) {
			collectFields(f.Type, out)
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
}

var (
	regionType      = reflect.TypeFor[api.Region]()
	colorsType      = reflect.TypeFor[api.Colors]()
	unmarshalerType = reflect.TypeFor[json.UnmarshalerFrom]()
)

// queryValue turns the values of one parameter into the JSON of its member, so the strict JSON decoder reports bad
// values with the member's path.
func queryValue(name string, t reflect.Type, vals []string) ([]byte, error) {
	if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
		out := []byte{'['}
		for i, v := range vals {
			if i > 0 {
				out = append(out, ',')
			}
			out = append(out, scalarJSON(t.Elem(), v)...)
		}
		return append(out, ']'), nil
	}
	if len(vals) != 1 {
		return nil, api.Invalid(name, "give the parameter once")
	}
	v := vals[0]
	base := t
	if base.Kind() == reflect.Pointer {
		base = base.Elem()
	}
	if base == regionType {
		parts := strings.Split(v, ",")
		if len(parts) != 4 {
			return nil, api.Invalid(name, "a region is row,col,rows,cols")
		}
		var n [4]int
		for i, p := range parts {
			x, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil {
				return nil, api.Invalid(name, "a region is four integers: row,col,rows,cols")
			}
			n[i] = x
		}
		return fmt.Appendf(nil, `{"row":%d,"col":%d,"rows":%d,"cols":%d}`, n[0], n[1], n[2], n[3]), nil
	}
	if base == colorsType {
		fg, bg, ok := strings.Cut(v, ",")
		if !ok {
			return nil, api.Invalid(name, "colors are fg,bg: two \"#rrggbb\" colors")
		}
		colorType := reflect.TypeFor[api.Color]()
		out := []byte{'{'}
		for _, m := range [][2]string{{"fg", fg}, {"bg", bg}} {
			if m[1] = strings.TrimSpace(m[1]); m[1] == "" {
				continue // a color left out
			}
			if len(out) > 1 {
				out = append(out, ',')
			}
			out = append(append(out, `"`+m[0]+`":`...), scalarJSON(colorType, m[1])...)
		}
		return append(out, '}'), nil
	}
	return scalarJSON(t, v), nil
}

// scalarJSON writes a parameter value as the JSON value its Go type expects: numbers and booleans as literals when
// they parse as such, everything else as a string, so a mismatch fails in the decoder with a clear message.
func scalarJSON(t reflect.Type, v string) []byte {
	base := t
	if base.Kind() == reflect.Pointer {
		base = base.Elem()
	}
	quoted := func() []byte {
		b, _ := jsontext.AppendQuote(nil, v)
		return b
	}
	isInt := func() bool {
		_, err := strconv.ParseInt(v, 10, 64)
		if err == nil {
			return true
		}
		_, err = strconv.ParseUint(v, 10, 64)
		return err == nil
	}
	if reflect.PointerTo(base).Implements(unmarshalerType) {
		if isInt() {
			return []byte(v)
		}
		return quoted()
	}
	switch base.Kind() {
	case reflect.Bool:
		if v == "true" || v == "false" {
			return []byte(v)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if isInt() {
			return []byte(v)
		}
	}
	return quoted()
}
