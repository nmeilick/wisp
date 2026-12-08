// Package testfill sets every field of a request struct to a non-zero value by reflection, so a test can check that
// a path carries every field, including fields added later.
package testfill

import (
	"encoding/json/jsontext"
	"fmt"
	"reflect"
	"time"
)

// Fill sets every exported field reachable from the struct v points to: true, 7, "x7", one element per slice and
// map, a value behind every pointer. A struct type nested in itself (a condition of conditions) is filled at its
// outermost place only. It returns the paths of fields it could not fill (interfaces, and nesting deeper than it
// goes). A duration is seven seconds, which survives encodings that round to milliseconds. Each value in use is
// set as is wherever its type appears, for types whose fields exclude each other (a union).
func Fill(v any, use ...any) []string {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.Elem().Kind() != reflect.Struct {
		panic(fmt.Sprintf("testfill: Fill needs a pointer to a struct, not %T", v))
	}
	f := filler{open: map[reflect.Type]bool{}, use: map[reflect.Type]reflect.Value{}}
	for _, u := range use {
		f.use[reflect.TypeOf(u)] = reflect.ValueOf(u)
	}
	f.fill(rv.Elem(), rv.Elem().Type().Name(), 0)
	return f.skipped
}

var (
	timeType  = reflect.TypeFor[time.Time]()
	valueType = reflect.TypeFor[jsontext.Value]()
)

type filler struct {
	open    map[reflect.Type]bool // struct types being filled
	use     map[reflect.Type]reflect.Value
	skipped []string
}

func (f *filler) fill(v reflect.Value, path string, depth int) {
	if depth > 16 {
		f.skipped = append(f.skipped, path)
		return
	}
	if u, ok := f.use[v.Type()]; ok {
		v.Set(u)
		return
	}
	switch v.Type() {
	case timeType:
		v.Set(reflect.ValueOf(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)))
		return
	case valueType:
		v.SetBytes([]byte(`7`))
		return
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if v.Type().Name() == "Duration" {
			v.SetInt(int64(7 * time.Second))
		} else {
			v.SetInt(7)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7.5)
	case reflect.String:
		v.SetString("x7")
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		f.fill(p.Elem(), path, depth+1)
		v.Set(p)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		f.fill(s.Index(0), path+"[0]", depth+1)
		v.Set(s)
	case reflect.Array:
		for i := range v.Len() {
			f.fill(v.Index(i), fmt.Sprintf("%s[%d]", path, i), depth+1)
		}
	case reflect.Map:
		m := reflect.MakeMapWithSize(v.Type(), 1)
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		f.fill(k, path+".key", depth+1)
		f.fill(e, path+"[key]", depth+1)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Struct:
		t := v.Type()
		if f.open[t] {
			return // nested in itself: filled further out
		}
		f.open[t] = true
		defer delete(f.open, t)
		for i := range t.NumField() {
			if sf := t.Field(i); sf.IsExported() {
				f.fill(v.Field(i), path+"."+sf.Name, depth+1)
			}
		}
	default:
		f.skipped = append(f.skipped, path)
	}
}

// Diff returns the paths of the fields in which got differs from want; both are values of the same struct type.
func Diff(want, got any) []string {
	var out []string
	diff(reflect.ValueOf(want), reflect.ValueOf(got), reflect.TypeOf(want).Name(), &out)
	return out
}

func diff(a, b reflect.Value, path string, out *[]string) {
	if a.Kind() == reflect.Struct && a.Type() != timeType {
		for i := range a.NumField() {
			if f := a.Type().Field(i); f.IsExported() {
				diff(a.Field(i), b.Field(i), path+"."+f.Name, out)
			}
		}
		return
	}
	if a.Kind() == reflect.Pointer && !a.IsNil() && !b.IsNil() {
		diff(a.Elem(), b.Elem(), path, out)
		return
	}
	if !reflect.DeepEqual(a.Interface(), b.Interface()) {
		*out = append(*out, fmt.Sprintf("%s: sent %v, got %v", path, a.Interface(), b.Interface()))
	}
}

// Shared returns the names of the fields that a and b both have, under the same name and type, with different
// values: a struct built from another (options taken from wider options) carries what they share.
func Shared(a, b any) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	var out []string
	for i := range va.NumField() {
		f := va.Type().Field(i)
		g, ok := vb.Type().FieldByName(f.Name)
		if !f.IsExported() || !ok || g.Type != f.Type {
			continue
		}
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.FieldByIndex(g.Index).Interface()) {
			out = append(out, f.Name)
		}
	}
	return out
}

// Missing returns the names of the fields of from that to lacks, or holds with another value: to carries from's
// fields under the same names (an options struct and the frame built from it).
func Missing(from, to any) []string {
	a, b := reflect.ValueOf(from), reflect.ValueOf(to)
	var out []string
	for i := range a.NumField() {
		f := a.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		g := b.FieldByName(f.Name)
		if !g.IsValid() || !reflect.DeepEqual(a.Field(i).Interface(), g.Interface()) {
			out = append(out, f.Name)
		}
	}
	return out
}
