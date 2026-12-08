package api

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// Decode decodes one request body strictly: unknown members, duplicate member names, invalid UTF-8, and trailing
// data fail. Every failure is a bad_request *Error whose Field is the dotted path of the offending member.
func Decode(data []byte, v any) error {
	return decodeErr(data, json.Unmarshal(data, v, json.RejectUnknownMembers(true)))
}

// DecodeReader decodes a request body like [Decode], reading at most limit bytes; a longer body fails with
// too_large.
func DecodeReader(r io.Reader, limit int64, v any) error {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return &Error{Class: ClassInvalid, Code: CodeBadRequest, Message: "reading the body: " + err.Error()}
	}
	if int64(len(data)) > limit {
		return Errorf(CodeTooLarge, "the body is larger than %d bytes", limit)
	}
	return Decode(data, v)
}

// DecodeLenient decodes a response or server frame: unknown members are ignored, so a client keeps working when a
// newer server adds fields. Syntax errors still fail.
func DecodeLenient(data []byte, v any) error {
	return decodeErr(data, json.Unmarshal(data, v))
}

// Encode encodes v as compact JSON with members in declaration order and map keys sorted, so equal values give
// equal bytes.
func Encode(v any) ([]byte, error) {
	return json.Marshal(v, json.Deterministic(true))
}

// decodeErr turns a decoding error of data into a bad_request *Error.
func decodeErr(data []byte, err error) error {
	if err == nil {
		return nil
	}
	var ptr jsontext.Pointer
	msg := err.Error()
	if se, ok := errors.AsType[*json.SemanticError](err); ok {
		ptr = se.JSONPointer
		switch {
		case errors.Is(se.Err, json.ErrUnknownName):
			msg = "unknown member"
		case se.Err != nil:
			if inner, ok := errors.AsType[*Error](se.Err); ok {
				inner.Field = joinField(fieldPath(data, ptr), inner.Field)
				return inner
			}
			msg = se.Err.Error()
		case se.JSONKind != 0 && se.GoType != nil:
			msg = fmt.Sprintf("expected %s, got a JSON %s", jsonKindOf(se.GoType.Kind().String()), kindName(se.JSONKind))
		}
	} else if e, ok := errors.AsType[*Error](err); ok {
		return e
	} else if se, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		ptr = se.JSONPointer
		msg = "malformed JSON: " + se.Err.Error()
	}
	return &Error{Class: ClassInvalid, Code: CodeBadRequest, Message: msg, Field: fieldPath(data, ptr)}
}

func jsonKindOf(goKind string) string {
	switch goKind {
	case "struct", "map":
		return "an object"
	case "slice", "array":
		return "an array"
	case "string":
		return "a string"
	case "bool":
		return "a boolean"
	default:
		return "a number"
	}
}

func kindName(k jsontext.Kind) string {
	switch k {
	case 'n':
		return "null"
	case 'f', 't':
		return "boolean"
	case '"':
		return "string"
	case '0':
		return "number"
	case '{':
		return "object"
	case '[':
		return "array"
	default:
		return "value"
	}
}

// fieldPath turns a JSON pointer such as /steps/2/keys/0 into the dotted path steps[2].keys[0]. data, the document
// the pointer points into, tells array indexes from object members whose names are numbers, such as meta key "0"
// (meta.0); where data does not say (it does not parse, or the pointer leaves it), a number counts as an index.
func fieldPath(data []byte, p jsontext.Pointer) string {
	var cur any
	known := p != "" && json.Unmarshal(data, &cur, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) == nil
	var b strings.Builder
	for tok := range p.Tokens() {
		_, err := strconv.ParseUint(tok, 10, 64)
		index := err == nil
		if known {
			switch c := cur.(type) {
			case []any:
				index = true
				if n, err := strconv.Atoi(tok); err == nil && n >= 0 && n < len(c) {
					cur = c[n]
				} else {
					known = false
				}
			case map[string]any:
				index = false
				cur, known = c[tok]
			default:
				known = false
			}
		}
		if index && b.Len() > 0 {
			b.WriteString("[" + tok + "]")
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(tok)
	}
	return b.String()
}

func joinField(outer, inner string) string {
	switch {
	case outer == "":
		return inner
	case inner == "":
		return outer
	case strings.HasPrefix(inner, "["):
		return outer + inner
	default:
		return outer + "." + inner
	}
}

// Duration is a time.Duration that travels as a non-negative integer count of milliseconds. Its zero value means
// "the default" wherever it appears.
type Duration time.Duration

// Std returns d as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// Millis returns d in whole milliseconds, rounded up so a positive duration never becomes zero.
func (d Duration) Millis() int64 {
	ms := int64(d / Duration(time.Millisecond))
	if d%Duration(time.Millisecond) > 0 {
		ms++
	}
	return ms
}

// String formats d like time.Duration.
func (d Duration) String() string { return time.Duration(d).String() }

// MarshalJSONTo writes d as integer milliseconds.
func (d Duration) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.Int(d.Millis()))
}

// UnmarshalJSONFrom reads integer milliseconds; fractions, negatives, and overflow fail.
func (d *Duration) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '0' {
		return errors.New("expected milliseconds as an integer")
	}
	ms, err := strconv.ParseInt(tok.String(), 10, 64)
	if err != nil || ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("expected milliseconds as a non-negative integer")
	}
	*d = Duration(time.Duration(ms) * time.Millisecond)
	return nil
}

// Opt is a member of a JSON merge patch (RFC 7396): absent leaves the target alone, null resets it to its zero value,
// and any other value sets it. Set reports whether the member was present at all.
type Opt[T any] struct {
	Set   bool
	Value T
}

// Some returns an Opt that sets v.
func Some[T any](v T) Opt[T] { return Opt[T]{Set: true, Value: v} }

// IsZero reports whether the member is absent, so `omitzero` leaves it out.
func (o Opt[T]) IsZero() bool { return !o.Set }

// MarshalJSONTo writes the value.
func (o Opt[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	return json.MarshalEncode(enc, o.Value)
}

// UnmarshalJSONFrom marks the member present and reads its value; null leaves the zero value.
func (o *Opt[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	o.Set = true
	var zero T
	o.Value = zero
	if dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		return err
	}
	return json.UnmarshalDecode(dec, &o.Value)
}
