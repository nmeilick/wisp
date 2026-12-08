package api

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// goldenSeeds adds the committed wire vectors of testdata/frames.golden to the corpus, text or binary ones.
func goldenSeeds(f *testing.F, binary bool) {
	data, err := os.ReadFile("testdata/frames.golden")
	if err != nil {
		f.Fatal(err)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		fields := strings.SplitN(sc.Text(), " ", 4)
		if len(fields) != 4 || (fields[2] == "binary") != binary {
			continue
		}
		if binary {
			raw, err := hex.DecodeString(fields[3])
			if err != nil {
				f.Fatal(err)
			}
			f.Add(raw)
		} else {
			f.Add([]byte(fields[3]))
		}
	}
}

var streamKinds = []StreamKind{StreamAttach, StreamFeed, StreamLease, StreamEvents, StreamTopics}

func FuzzDecodeBinary(f *testing.F) {
	goldenSeeds(f, true)
	f.Add([]byte{KindOutput | KindOffset | KindTimestamped, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 2, 'x'})
	f.Fuzz(func(t *testing.T, data []byte) {
		fr, err := DecodeBinary(data)
		if err != nil {
			return
		}
		for _, k := range streamKinds {
			_ = ValidateFrame(k, fr, DefaultLimits())
		}
		enc, isBinary, err := EncodeFrame(fr)
		if err != nil || !isBinary {
			t.Fatalf("re-encoding %#v: binary %v, %v", fr, isBinary, err)
		}
		back, err := DecodeBinary(enc)
		if err != nil {
			t.Fatalf("decoding the re-encoded frame: %v", err)
		}
		again, _, err := EncodeFrame(back)
		if err != nil || !bytes.Equal(again, enc) {
			t.Fatalf("encoding is not stable: %x then %x (%v)", enc, again, err)
		}
	})
}

func FuzzDecodeText(f *testing.F) {
	goldenSeeds(f, false)
	f.Add([]byte(`{"type":"open","stream":"attach","session":"x","attach":{"role":"writer","cols":-1}}`))
	f.Add([]byte(`{"type":"call","topic":"t","id":1,"timeout_ms":1e300,"data":[[[[{}]]]]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, dir := range []Direction{ToServer, ToClient} {
			fr, err := DecodeText(data, dir)
			if err != nil {
				continue
			}
			if dir == ToServer {
				for _, k := range streamKinds {
					_ = ValidateFrame(k, fr, DefaultLimits())
				}
				if o, ok := fr.(Open); ok {
					_ = o.Validate(DefaultLimits())
				}
			}
			if _, ok := fr.(Unknown); ok {
				continue
			}
			enc, isBinary, err := EncodeFrame(fr)
			if err != nil || isBinary {
				t.Fatalf("re-encoding %#v: binary %v, %v", fr, isBinary, err)
			}
			back, err := DecodeText(enc, dir)
			if err != nil {
				t.Fatalf("decoding the re-encoded frame %s: %v", enc, err)
			}
			again, _, err := EncodeFrame(back)
			if err != nil || !bytes.Equal(again, enc) {
				t.Fatalf("encoding is not stable:\n%s\n%s\n(%v)", enc, again, err)
			}
		}
	})
}

// requestTypes are the request bodies a client sends, each with its validation.
var requestTypes = []func(data []byte) (any, error){
	decodeValidate(func(v Spec) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v Batch) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v ViewSpec) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v Until) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v Condition) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v SessionPatch) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v SelfPatch) error { return v.Validate([]string{"a", "b"}, DefaultLimits()) }),
	decodeValidate(func(v GroupSpec) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v RecordingSpec) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v MarkRequest) error { return v.Validate() }),
	decodeValidate(func(v TokenSpec) error { return v.Validate("token") }),
	decodeValidate(func(v LockSpec) error { return v.Validate("lock") }),
	decodeValidate(func(v StopOptions) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v RespawnOptions) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v Filter) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v CommandsQuery) error { return v.Validate() }),
	decodeValidate(func(v AttachOptions) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v FeedOptions) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v AcquireOptions) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v EventFilter) error { return v.Validate(DefaultLimits()) }),
	decodeValidate(func(v Suggestion) error { return v.Validate() }),
	decodeValidate(func(v []Alert) error { return ValidateAlerts(v, "alerts", DefaultLimits()) }),
}

func decodeValidate[T any](validate func(T) error) func([]byte) (any, error) {
	return func(data []byte) (any, error) {
		var v T
		if err := Decode(data, &v); err != nil {
			return nil, err
		}
		if err := validate(v); err != nil {
			return nil, err
		}
		enc, err := Encode(v)
		if err != nil {
			return nil, err
		}
		var back T
		return v, Decode(enc, &back)
	}
}

// FuzzDecodeRequest decodes request bodies strictly and validates them. A valid request must encode to a body that
// decodes again.
func FuzzDecodeRequest(f *testing.F) {
	seeds := []struct {
		which byte
		body  string
	}{
		{0, `{"group":"g","member":"m","meta":{"k":"v"},"program":{"argv":["sh","-c","x"],"env":["A=b"]},"cols":80,"rows":24,"alerts":[{"name":"n","when":{"text":"x"}}]}`},
		{1, `{"steps":[{"text":"ls"},{"keys":["C-c","enter"]},{"paste":"x"},{"sleep_ms":5},{"mouse":{"button":"left","x":1,"y":2}}]}`},
		{2, `{"format":"grid","region":{"row":1,"col":1,"rows":2,"cols":3}}`},
		{3, `{"any":[{"text":"done","icase":true},{"regex":"a+b"},{"idle_ms":1000},{"ended":true}],"timeout_ms":5000}`},
		{4, `{"all":[{"text":"x","gone":true},{"regex":"(a|b)*c"},{"settled_ms":10},{"prompt":true}]}`},
		{5, `{"name":"x","meta":{"a":null}}`},
		{11, `{"tokens":[{"label":"a","role":"own","secret":"a-long-human-chosen-secret","ttl_ms":1000}],"suggest_meta":["a"]}`},
		{21, `[{"name":"n","when":{"regex":"x"}}]`},
	}
	for _, s := range seeds {
		f.Add(s.which, []byte(s.body))
	}
	f.Fuzz(func(t *testing.T, which byte, data []byte) {
		_, err := requestTypes[int(which)%len(requestTypes)](data)
		if err != nil {
			if _, ok := err.(*Error); !ok {
				t.Fatalf("error %T is not an *api.Error: %v", err, err)
			}
		}
	})
}

func FuzzParseRef(f *testing.F) {
	for _, s := range []string{"_saaaaaaaaaaaaaaab", "3", "dev/db", "build", "#2", "dev/", "/x", "-1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r, err := ParseRef(s)
		if err != nil {
			return
		}
		back, err := ParseRef(r.String())
		if err != nil || back != r {
			t.Fatalf("%q parsed as %+v, whose string %q parses as %+v (%v)", s, r, r.String(), back, err)
		}
	})
}

func FuzzParseKey(f *testing.F) {
	for _, s := range []string{"enter", "C-c", "M-x", "C-S-up", "f5", "a", "-", "C--", "D-A-pgdn", "é", "C-é"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		k, err := ParseKey(s)
		if err != nil {
			return
		}
		back, err := ParseKey(k.String())
		if err != nil || back != k {
			t.Fatalf("%q parsed as %+v, whose string %q parses as %+v (%v)", s, k, k.String(), back, err)
		}
	})
}

func FuzzParseColor(f *testing.F) {
	for _, s := range []string{"#ff0000", "12", "red", "#abc", "255", "bright-blue"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c, err := ParseColor(s)
		if err != nil {
			return
		}
		back, err := ParseColor(c.String())
		if err != nil || back != c {
			t.Fatalf("%q parsed as %v, whose string %q parses as %v (%v)", s, c, c.String(), back, err)
		}
	})
}
