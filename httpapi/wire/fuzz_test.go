package wire

import (
	"bytes"
	"net/url"
	"testing"

	"github.com/nmeilick/wisp/api"
)

// queryTypes are the request types that travel in query strings, with the parameters their routes read themselves.
var queryTypes = []struct {
	new  func() any
	skip []string
}{
	{func() any { return new(api.Filter) }, nil},
	{func() any { return new(api.RemoveOptions) }, nil},
	{func() any { return new(api.ViewSpec) }, nil},
	{func() any { return new(api.CommandsQuery) }, nil},
	{func() any { return new(api.AttachOptions) }, nil},
	{func() any { return new(api.FeedOptions) }, []string{FramesParam}},
	{func() any { return new(api.LeaseOptions) }, []string{FramesParam}},
	{func() any { return new(api.EventFilter) }, []string{FramesParam}},
	{func() any { return new(api.TopicOptions) }, []string{FramesParam}},
}

// FuzzDecodeQuery decodes query strings into request types. A decoded request must encode to a query that decodes
// to the same request.
func FuzzDecodeQuery(f *testing.F) {
	for _, s := range []struct {
		which byte
		q     string
	}{
		{0, "group=dev&meta.a=b&meta.c=&state=running&state=ended"},
		{2, "format=grid&region=1,2,3,4&scrollback=true&tail=3"},
		{3, "last=5&after=3"},
		{4, "role=writer&cols=80&rows=24&end_on_close=true&on_slow=end&since=9"},
		{7, "group=g&sections=activity&since=e1.42&frames=mode"},
		{1, "force=true"},
	} {
		f.Add(s.which, s.q)
	}
	f.Fuzz(func(t *testing.T, which byte, raw string) {
		qt := queryTypes[int(which)%len(queryTypes)]
		q, err := url.ParseQuery(raw)
		if err != nil {
			return
		}
		v := qt.new()
		if err := DecodeQuery(q, v, qt.skip...); err != nil {
			if _, ok := err.(*api.Error); !ok {
				t.Fatalf("error %T is not an *api.Error: %v", err, err)
			}
			return
		}
		first, err := api.Encode(v)
		if err != nil {
			t.Fatalf("encoding %#v: %v", v, err)
		}
		enc, err := EncodeQuery(v)
		if err != nil {
			return // some values (nested objects) cannot travel back in a query
		}
		back := qt.new()
		if err := DecodeQuery(enc, back); err != nil {
			t.Fatalf("%q decoded, but its encoding %q does not: %v", raw, enc.Encode(), err)
		}
		second, err := api.Encode(back)
		if err != nil || !bytes.Equal(first, second) {
			t.Fatalf("round trip of %q changed the request:\n%s\n%s", raw, first, second)
		}
	})
}
