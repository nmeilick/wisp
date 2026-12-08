package wire

import (
	"errors"
	"net/url"
	"reflect"
	"testing"

	"github.com/nmeilick/wisp/api"
)

func TestQueryRoundTrip(t *testing.T) {
	from := uint64(0)
	cases := []any{
		&api.ViewSpec{Format: api.Format("grid"), Tail: 3, Region: &api.Region{Row: 1, Col: 2, Rows: 3, Cols: 4},
			AfterInput: api.LatestInput(), MaxBytes: 10},
		&api.Filter{Match: "a*", Meta: map[string]string{"k.x": "v w", "y": ""}},
		&api.AttachOptions{Role: "writer", From: &from, Heartbeat: api.Duration(1500 * 1e6), Label: "true",
			Colors: &api.Colors{Fg: api.RGB(1, 2, 3), Bg: api.PaletteColor(4)}},
		&api.EventFilter{Sessions: []api.ID{"_sabcdefghijklmnop", "_sbcdefghijklmnopq"}, Kinds: []api.EventKind{"bell"}},
	}
	for _, in := range cases {
		q, err := EncodeQuery(in)
		if err != nil {
			t.Fatalf("%T: encode: %v", in, err)
		}
		out := reflect.New(reflect.TypeOf(in).Elem()).Interface()
		if err := DecodeQuery(q, out); err != nil {
			t.Fatalf("%T: decode %s: %v", in, q.Encode(), err)
		}
		if !reflect.DeepEqual(in, out) {
			t.Errorf("%T: round trip of %s gave %+v, want %+v", in, q.Encode(), out, in)
		}
	}
}

func TestDecodeQueryStrict(t *testing.T) {
	cases := map[string]string{
		"tail=x":         "tail",
		"bogus=1":        "bogus",
		"tail=1&tail=2":  "tail",
		"region=1,2":     "region",
		"scrollback=yes": "scrollback",
		"meta.k=v":       "meta.k",
	}
	for raw, field := range cases {
		q, _ := url.ParseQuery(raw)
		var v api.ViewSpec
		err := DecodeQuery(q, &v)
		e, ok := errors.AsType[*api.Error](err)
		if !ok || e.Code != api.CodeBadRequest || e.Field != field {
			t.Errorf("%s: got %v, want bad_request on %s", raw, err, field)
		}
	}
}
