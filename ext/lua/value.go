package lua

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp/api"
)

const maxDepth = 64

// fromJSON turns a JSON value into a Lua value: objects and arrays become tables (arrays marked so they encode back
// as arrays), null becomes nil, and integral numbers become integers.
func (x *Runtime) fromJSON(data []byte) (rt.Value, error) {
	if len(data) == 0 {
		return rt.NilValue, nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	v, err := x.decodeValue(dec, 0)
	if err != nil {
		return rt.NilValue, err
	}
	return v, nil
}

func (x *Runtime) decodeValue(dec *jsontext.Decoder, depth int) (rt.Value, error) {
	if depth > maxDepth {
		return rt.NilValue, errors.New("JSON nests too deeply")
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return rt.NilValue, err
	}
	x.r.RequireCPU(1)
	switch tok.Kind() {
	case 'n':
		return rt.NilValue, nil
	case 't', 'f':
		return rt.BoolValue(tok.Bool()), nil
	case '"':
		return rt.StringValue(tok.String()), nil
	case '0':
		raw := tok.String()
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return rt.IntValue(n), nil
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return rt.NilValue, err
		}
		return rt.FloatValue(f), nil
	case '[':
		t := x.r.NewTable()
		x.markArray(t)
		for i := int64(1); dec.PeekKind() != ']'; i++ {
			v, err := x.decodeValue(dec, depth+1)
			if err != nil {
				return rt.NilValue, err
			}
			x.r.SetTable(t, rt.IntValue(i), v)
		}
		_, err := dec.ReadToken()
		return rt.TableValue(t), err
	case '{':
		t := x.r.NewTable()
		for dec.PeekKind() != '}' {
			k, err := dec.ReadToken()
			if err != nil {
				return rt.NilValue, err
			}
			name := k.String()
			v, err := x.decodeValue(dec, depth+1)
			if err != nil {
				return rt.NilValue, err
			}
			x.r.SetTable(t, rt.StringValue(name), v)
		}
		_, err := dec.ReadToken()
		return rt.TableValue(t), err
	}
	return rt.NilValue, fmt.Errorf("unexpected JSON token %v", tok.Kind())
}

// toJSON encodes a Lua value as JSON: a table whose keys are exactly 1..n is an array (an empty one only when marked
// with wisp.array), any other table an object with string keys, sorted. Functions, coroutines, and cycles fail.
func (x *Runtime) toJSON(v rt.Value) ([]byte, error) { return x.toJSONMax(v, maxJSONBytes) }

// maxJSONBytes bounds every value an extension encodes; the server's own limits are lower.
const maxJSONBytes = 1 << 20

// toJSONMax is toJSON that fails once the encoding grows past limit bytes. Each value costs a CPU tick, so a
// callback pays for what it encodes.
func (x *Runtime) toJSONMax(v rt.Value, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf, jsontext.EscapeForHTML(false))
	if err := x.encodeValue(enc, v, 0, limit); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (x *Runtime) encodeValue(enc *jsontext.Encoder, v rt.Value, depth int, limit int64) error {
	if depth > maxDepth {
		return errors.New("the value nests too deeply (or refers to itself)")
	}
	if enc.OutputOffset() > limit {
		return fmt.Errorf("the value is larger than %d bytes as JSON", limit)
	}
	x.r.RequireCPU(1)
	switch v.Type() {
	case rt.NilType:
		return enc.WriteToken(jsontext.Null)
	case rt.BoolType:
		return enc.WriteToken(jsontext.Bool(v.AsBool()))
	case rt.IntType:
		return enc.WriteToken(jsontext.Int(v.AsInt()))
	case rt.FloatType:
		f := v.AsFloat()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("NaN and infinities have no JSON form")
		}
		return enc.WriteToken(jsontext.Float(f))
	case rt.StringType:
		return enc.WriteToken(jsontext.String(v.AsString()))
	case rt.TableType:
		return x.encodeTable(enc, v.AsTable(), depth, limit)
	}
	return fmt.Errorf("a %s has no JSON form", v.TypeName())
}

func (x *Runtime) encodeTable(enc *jsontext.Encoder, t *rt.Table, depth int, limit int64) error {
	var keys []rt.Value
	n := int64(0)
	ints := true
	for k, _, ok := t.Next(rt.NilValue); ok && !k.IsNil(); k, _, ok = t.Next(k) {
		if int64(len(keys)) >= limit/2 {
			return fmt.Errorf("the value is larger than %d bytes as JSON", limit)
		}
		x.r.RequireCPU(1)
		keys = append(keys, k)
		if i, isInt := k.TryInt(); isInt && k.Type() == rt.IntType && i >= 1 {
			n = max(n, i)
		} else {
			ints = false
		}
	}
	if ints && (len(keys) > 0 || x.isArray(t)) && n == int64(len(keys)) {
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		for i := int64(1); i <= n; i++ {
			if err := x.encodeValue(enc, t.Get(rt.IntValue(i)), depth+1, limit); err != nil {
				return err
			}
		}
		return enc.WriteToken(jsontext.EndArray)
	}
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		s, ok := k.TryString()
		if !ok {
			if k.Type() == rt.IntType || k.Type() == rt.FloatType {
				s, _ = k.ToString()
			} else {
				return fmt.Errorf("a table key of type %s has no JSON form", k.TypeName())
			}
		}
		names = append(names, s)
	}
	slices.Sort(names)
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for i, name := range names {
		if i > 0 && names[i-1] == name {
			return fmt.Errorf("the key %q appears twice", name)
		}
		if err := enc.WriteToken(jsontext.String(name)); err != nil {
			return err
		}
		val := t.Get(rt.StringValue(name))
		if val.IsNil() {
			if n, err := strconv.ParseInt(name, 10, 64); err == nil {
				val = t.Get(rt.IntValue(n))
			}
		}
		if err := x.encodeValue(enc, val, depth+1, limit); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

// markArray marks t to encode as a JSON array even when empty.
func (x *Runtime) markArray(t *rt.Table) {
	if t.Metatable() == nil {
		t.SetMetatable(x.arrayMeta)
	}
}

func (x *Runtime) isArray(t *rt.Table) bool {
	return t.Metatable() == x.arrayMeta
}

// decodeArg turns a Lua table into one of the api request types through JSON, strictly: unknown members fail.
func (x *Runtime) decodeArg(v rt.Value, into any) error {
	data, err := x.toJSON(v)
	if err != nil {
		return err
	}
	return api.Decode(data, into)
}

// encodeResult turns an api value into a Lua value through JSON.
func (x *Runtime) encodeResult(v any) rt.Value {
	data, err := api.Encode(v)
	if err != nil {
		return rt.NilValue
	}
	lv, err := x.fromJSON(data)
	if err != nil {
		return rt.NilValue
	}
	return lv
}

// fail is the Lua form of a failed call: nil, code, message.
func fail(code, msg string) []rt.Value {
	return []rt.Value{rt.NilValue, rt.StringValue(code), rt.StringValue(msg)}
}

// failErr is fail for a Go error: an *api.Error keeps its code; a timeout is "timeout"; anything else "failed".
func failErr(err error) []rt.Value {
	if errors.Is(err, context.DeadlineExceeded) {
		return fail("timeout", err.Error())
	}
	if e, ok := errors.AsType[*api.Error](err); ok {
		return fail(string(e.Code), e.Message)
	}
	return fail("failed", err.Error())
}

func ok1(v rt.Value) []rt.Value { return []rt.Value{v} }

// field reads t[name].
func field(t *rt.Table, name string) rt.Value { return t.Get(rt.StringValue(name)) }

func setField(r *rt.Runtime, t *rt.Table, name string, v rt.Value) {
	r.SetTable(t, rt.StringValue(name), v)
}

// stringArg reads argument i as a string; numbers convert as in Lua's own library functions.
func stringArg(c *rt.GoCont, i int) (string, error) {
	if i >= c.NArgs() {
		return "", fmt.Errorf("bad argument #%d (string expected, got no value)", i+1)
	}
	v := c.Arg(i)
	switch v.Type() {
	case rt.StringType:
		return v.AsString(), nil
	case rt.IntType, rt.FloatType:
		s, _ := v.ToString()
		return s, nil
	}
	return "", fmt.Errorf("bad argument #%d (string expected, got %s)", i+1, v.TypeName())
}
