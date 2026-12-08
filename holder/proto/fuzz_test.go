package proto

import (
	"bytes"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// callArgs decodes a call's arguments as the holder does for its method.
func callArgs(method string, args jsontext.Value) error {
	var v any
	switch method {
	case MethodPatch:
		v = new(api.SessionPatch)
	case MethodScreen:
		v = new(api.ViewSpec)
	case MethodWait:
		v = new(api.Until)
	case MethodInput:
		v = new(api.Batch)
	case MethodResize:
		v = new(Size)
	case MethodStop:
		v = new(StopArgs)
	case MethodRespawn:
		v = new(api.RespawnOptions)
	case MethodRemove:
		v = new(api.RemoveOptions)
	case MethodAck:
		v = new(api.Ack)
	case MethodCommands:
		v = new(api.CommandsQuery)
	case MethodPutAlert:
		v = new(api.Alert)
	case MethodDeleteAlert:
		v = new(Name)
	case MethodStartRecording:
		v = new(api.RecordingSpec)
	case MethodMarkRecording:
		v = new(api.MarkRequest)
	case MethodDetach, MethodRevoke:
		v = new(Client)
	case MethodKeepLock:
		v = new(LockArgs)
	case MethodCompact:
		v = new(CompactArgs)
	case MethodUpgrade:
		v = new(UpgradeArgs)
	default:
		return nil
	}
	return api.Decode(args, v)
}

// FuzzDecode decodes holder protocol messages, and the arguments of calls. A decoded frame must encode to a message
// that decodes again, and encoding must be stable.
func FuzzDecode(f *testing.F) {
	resume := uint64(7)
	seeds := []Frame{
		Info{ProtoMin: 1, ProtoMax: 1, Features: []string{FeatureUpgrade}, ID: "_saaaaaaaaaaaaaaab", PID: 3, Epoch: 2,
			Output: OutputInfo{Oldest: 1, End: 9, Acked: 4}, Created: time.Unix(1, 0).UTC()},
		Hello{Proto: 1, Epoch: 3, Output: true, Resume: &resume, Window: 100, Features: []string{FeatureAdmit}},
		Welcome{Epoch: 3}, Reject{Reason: "busy"}, Fenced{}, Detach{}, Ack{Output: 10, Events: 2},
		Gap{From: 1, To: 5}, Missed{Count: 3, Through: 9}, ExitAck{},
		Call{ID: 1, Method: MethodScreen, Args: jsontext.Value(`{"format":"grid","history":3}`)},
		Call{ID: 2, Method: MethodKeepLock, Args: jsontext.Value(`{"lock":{"kind":"session","tokens":[{"role":"watch","sha256":"00"}]}}`)},
		Call{ID: 3, Method: MethodInput, Args: jsontext.Value(`{"steps":[{"text":"x"},{"key":"C-c"}]}`)},
		Cancel{ID: 1}, Reply{ID: 1, Result: jsontext.Value(`{"a":1}`)},
		Reply{ID: 2, Error: &api.Error{Class: api.ClassInvalid, Code: api.CodeBadRequest, Message: "m"}},
		StateEnd{Size: 3, Sum: "ab"}, StateStored{Size: 3}, NeedState{}, NoState{},
		Admit{ID: 4}, Admitted{ID: 4}, Release{ID: 4},
		Output{Offset: 5, Data: []byte("out")}, StateChunk{Data: []byte("WHST\x01")},
	}
	for _, s := range seeds {
		m, err := Encode(s)
		if err != nil {
			f.Fatalf("%T: %v", s, err)
		}
		f.Add(m.Binary, m.Data)
	}
	f.Fuzz(func(t *testing.T, binary bool, data []byte) {
		fr, err := Decode(stream.Message{Data: data, Binary: binary})
		if err != nil {
			return
		}
		switch v := fr.(type) {
		case Unknown:
			return
		case Call:
			_ = callArgs(v.Method, v.Args)
		}
		m, err := Encode(fr)
		if err != nil {
			t.Fatalf("re-encoding %#v: %v", fr, err)
		}
		back, err := Decode(m)
		if err != nil {
			t.Fatalf("decoding the re-encoded frame %q: %v", m.Data, err)
		}
		again, err := Encode(back)
		if err != nil || again.Binary != m.Binary || !bytes.Equal(again.Data, m.Data) {
			t.Fatalf("encoding is not stable:\n%q\n%q\n(%v)", m.Data, again.Data, err)
		}
	})
}
