package holder

import (
	"context"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// A stream whose admission the manager is still being asked about is not also reported as open, so the manager
// never counts it twice or lets it past its limit.
func TestReportAdmissionsSkipsStreamsBeingAsked(t *testing.T) {
	h := &Holder{admits: map[uint64]admission{
		1: {kind: api.StreamAttach, asking: true},
		2: {kind: api.StreamAttach},
	}}
	mine, theirs := stream.Pair(8)
	cc := &ctlConn{h: h, c: mine, features: []string{proto.FeatureAdmit}, ctx: context.Background()}
	h.reportAdmissions(cc)
	if err := cc.send(proto.Release{ID: 99}); err != nil {
		t.Fatal(err)
	}
	var reported []uint64
	for {
		m, err := theirs.ReadFrame(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		f, err := proto.Decode(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := f.(proto.Release); ok {
			break
		}
		reported = append(reported, f.(proto.Admit).ID)
	}
	if len(reported) != 1 || reported[0] != 2 {
		t.Fatalf("reported %v, want only stream 2", reported)
	}
}

// A stream that ended before an open report of it arrived is not counted by that report.
func TestLateOpenReportOfEndedStreamIsNotCounted(t *testing.T) {
	counted := 0
	l := &link{conn: &Conn{opts: AdoptOptions{
		Admit: func(api.StreamKind, api.AttachRole) (func(), error) { return func() {}, nil },
		AdmitOpen: func(api.StreamKind, api.AttachRole) func() {
			counted++
			return func() { counted-- }
		},
	}}, admitted: map[uint64]func(){}, released: map[uint64]bool{}}
	ctx := context.Background()
	l.release(5)
	if err := l.admit(ctx, proto.Admit{ID: 5, Kind: api.StreamAttach, Existing: true}); err != nil {
		t.Fatal(err)
	}
	// Reported open twice with its end in between: counted once, then given back.
	for _, step := range []func() error{
		func() error { return l.admit(ctx, proto.Admit{ID: 6, Kind: api.StreamAttach, Existing: true}) },
		func() error { l.release(6); return nil },
		func() error { return l.admit(ctx, proto.Admit{ID: 6, Kind: api.StreamAttach, Existing: true}) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if counted != 0 {
		t.Fatalf("%d streams counted, want 0", counted)
	}
}
