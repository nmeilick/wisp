//go:build linux || darwin

package session_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
)

// A snapshot and a frozen session's state decode through Check, and a thawed session carries on.
func TestSnapshotFreezeAndThaw(t *testing.T) {
	s := startHelper(t, nil)
	typeLine(t, s, "hello")
	waitMet(t, s, api.Condition{Text: "GOT:hello"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	state, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if method, err := session.Check(state, nil); err != nil || method != "snapshot" {
		t.Fatalf("check: %q %v", method, err)
	}
	if _, err := session.Check(state[:len(state)/2], nil); api.AsError(err).Code != api.CodeDamaged {
		t.Fatalf("check of a cut state: %v, want damaged", err)
	}

	fr, err := s.Freeze(ctx)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if fr.Handoff.Master < 0 || fr.Handoff.Pid == 0 {
		t.Fatalf("handoff %+v", fr.Handoff)
	}
	if _, err := session.Check(fr.State, nil); err != nil {
		t.Fatalf("check of the frozen state: %v", err)
	}
	fr.Thaw()
	typeLine(t, s, "after")
	waitMet(t, s, api.Condition{Text: "GOT:after"})
}

// A state taken while a file recording runs has a version that binaries unable to carry the recording refuse.
func TestStateWithRecordingNeedsANewerReader(t *testing.T) {
	s := startHelper(t, allowOutside)
	ctx := context.Background()
	if _, err := s.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(t.TempDir(), "r.cast")}); err != nil {
		t.Fatal(err)
	}
	state, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Version int `json:"version"`
	}
	if err := api.DecodeLenient(state, &v); err != nil || v.Version != 2 {
		t.Fatalf("state version %d (%v), want 2", v.Version, err)
	}
}

// A recording started after the snapshot the canary checked keeps the session from freezing.
func TestFreezeRefusesARecordingTheSnapshotMissed(t *testing.T) {
	s := startHelper(t, allowOutside)
	ctx := context.Background()
	if _, err := s.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(t.TempDir(), "r.cast")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Freeze(ctx); api.AsError(err).Code != api.CodeBusy {
		t.Fatalf("freeze: %v, want busy", err)
	}
	typeLine(t, s, "still here")
	waitMet(t, s, api.Condition{Text: "GOT:still here"})
}

// The scrollback a Compact lowers to goes into the state, so a restored session keeps the lower limit.
func TestCompactScrollbackSurvivesRestore(t *testing.T) {
	s := startHelper(t, nil)
	ctx := context.Background()
	if err := s.Compact(ctx, 1<<20); err != nil {
		t.Fatal(err)
	}
	state, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Spec struct {
			Scrollback int64 `json:"scrollback"`
		} `json:"spec"`
	}
	if err := api.DecodeLenient(state, &v); err != nil || v.Spec.Scrollback != 1<<20 {
		t.Fatalf("the state's scrollback is %d (%v), want %d", v.Spec.Scrollback, err, 1<<20)
	}
}
