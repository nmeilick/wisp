package api

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json/jsontext"
	"flag"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/internal/testfill"
)

var update = flag.Bool("update", false, "rewrite testdata/frames.golden from the frames in the test")

type vector struct {
	name  string
	dir   Direction
	frame Frame
}

func frameVectors() []vector {
	at := time.Date(2026, 12, 8, 10, 30, 0, 123456000, time.UTC)
	code := 0
	met := true
	return []vector{
		{"open-attach", ToServer, Open{Stream: StreamAttach, Session: "dev/db", Attach: &AttachOptions{Role: RoleWriter, Cols: 100, Rows: 30, EndOnClose: true}, Frames: []string{"mode"}}},
		{"open-events", ToServer, Open{Stream: StreamEvents, Events: &EventFilter{Group: "dev", Sections: []Section{SectionActivity}, Since: "e1.42"}}},
		{"resize", ToServer, Resize{Cols: 80, Rows: 24}},
		{"acquire", ToServer, Acquire{ID: 7, Force: true, Label: "laptop"}},
		{"release", ToServer, Release{ID: 8}},
		{"mark", ToServer, Mark{ID: 9, Label: "step 1"}},
		{"redraw", ToServer, RedrawRequest{}},
		{"ping", ToServer, Ping{ID: 3}},
		{"close", ToServer, Close{}},
		{"state", ToServer, FeedState{TTY: &TTY{Canonical: true}, Title: new("vim")}},
		{"exit-bridge", ToServer, Exited{Exit{Code: &code}}},
		{"push", ToServer, Push{Topic: "status", Data: jsontext.Value(`{"ready":true}`)}},
		{"call", ToServer, Call{Topic: "ask", ID: 1, Timeout: Duration(5 * time.Second), Data: jsontext.Value(`"may I?"`)}},
		{"reply", ToServer, Reply{ReplyTo: 4, Data: jsontext.Value(`"yes"`)}},
		{"emit", ToServer, Emit{Topic: "key", Data: jsontext.Value(`1`)}},
		{"ready", ToClient, Ready{Client: "_caaaaaaaaaaaaaaaa", Role: RoleViewer, Session: &SessionInfo{ID: "_saaaaaaaaaaaaaaab", Number: 2, Name: "build", Created: at}}},
		{"end", ToClient, End{Reason: EndError, Error: Errorf(CodeNoSession, "no session matches %q", "x")}},
		{"reset", ToClient, Reset{Cols: 80, Rows: 24, Offset: 1024, Seq: 77, Redraw: 512, Resync: true}},
		{"resized", ToClient, Resized{Cols: 100, Rows: 30, Seq: 78}},
		{"writer", ToClient, Writer{Change: WriterTaken, Writer: &ClientRef{ID: "_cbbbbbbbbbbbbbbbb", Label: "desk"}}},
		{"mode", ToClient, Mode{AltScreen: true, HiddenInput: &met, Modes: Modes{BracketedPaste: true, Mouse: "any"}}},
		{"marked", ToClient, Marked{Label: "step 1", Offset: 2048, At: at}},
		{"exit", ToClient, Exited{Exit{Signal: "SIGTERM", EndedBy: EndedByStop}}},
		{"error", ToClient, ErrorFrame{ID: 7, Error: &Error{Class: ClassConflict, Code: CodeBusy, Message: "another client writes"}}},
		{"pong", ToClient, Pong{ID: 3}},
		{"stop", ToClient, Stop{Reason: EndedByIdle, Force: true}},
		{"upsert", ToClient, Upsert{Cursor: "e1.43", ID: "_saaaaaaaaaaaaaaab", Sections: []Section{SectionActivity}, Session: SessionInfo{ID: "_saaaaaaaaaaaaaaab", Number: 2, Activity: &ActivityInfo{Seq: 80, InputSeq: 3, Offset: 4096, LastOutput: at}}}},
		{"gone", ToClient, Gone{Cursor: "e1.44", ID: "_saaaaaaaaaaaaaaab", Reason: GoneRemoved}},
		{"happened", ToClient, Happened{Cursor: "e1.45", ID: "_saaaaaaaaaaaaaaab", Kind: EventCommand, At: at, Command: &Command{N: 5, Line: "make", Exit: &code, StartSeq: 70, EndSeq: 79, Started: at, Ended: at, Head: "ok\n"}}},
		{"synced", ToClient, Synced{Cursor: "e1.45"}},
		{"resync", ToClient, Resync{Missed: 12}},
		{"group", ToClient, GroupState{Displays: 1, Controllers: 2, Keyboard: "_cbbbbbbbbbbbbbbbb"}},
		{"dropped", ToClient, Dropped{Count: 3}},
		{"output", ToClient, Output{Data: []byte("hi\r\n")}},
		{"output-ts", ToClient, Output{Data: []byte("x"), Time: at}},
		{"input", ToServer, Input{Data: []byte{0x03}}},
		{"input-ts", ToClient, Input{Data: []byte("ls\r"), Time: at}},
		{"redraw-ts", ToClient, Redraw{Data: []byte("\x1b[H"), Time: at}},
		{"open-feed", ToServer, Open{Stream: StreamFeed, Session: "bridge1", Feed: &FeedOptions{Grace: Duration(30 * time.Second)}}},
		{"mode-tty", ToClient, Mode{HiddenInput: &met, TTY: &TTY{Canonical: true}, Modes: Modes{}}},
		{"marked-program", ToClient, Marked{Label: "deploy", Offset: 4096, At: at, Source: MarkProgram}},
		{"command-end", ToClient, CommandMark{Phase: CommandEnd, N: 5, Exit: &code, Offset: 8192, At: at}},
		{"output-offset", ToClient, Output{Data: []byte("x"), Offset: 1000}},
		{"output-ts-offset", ToClient, Output{Data: []byte("x"), Time: at, Offset: 1000}},
		{"respawn", ToClient, Respawned{Seq: 90, Offset: 2048, Session: &SessionInfo{ID: "_saaaaaaaaaaaaaaab"}}},
		{"open-attach-respawn", ToServer, Open{Stream: StreamAttach, Session: "build", Attach: &AttachOptions{Role: RolePreview, Respawn: true}}},
		{"gap", ToClient, Gap{From: 1000, To: 5000, Output: true, At: at}},
		{"acquire-no-boxes", ToServer, Acquire{ID: 4, RequireNoBoxes: true}},
		{"acquire-colors", ToServer, Acquire{ID: 5, Colors: &Colors{Fg: RGB(0xdc, 0xd7, 0xba), Bg: RGB(0x1f, 0x1f, 0x28)}}},
	}
}

func encodeVector(t *testing.T, v vector) string {
	t.Helper()
	data, bin, err := EncodeFrame(v.frame)
	if err != nil {
		t.Fatalf("%s: %v", v.name, err)
	}
	dir := "server"
	if v.dir == ToClient {
		dir = "client"
	}
	if bin {
		return fmt.Sprintf("%s to-%s binary %s", v.name, dir, hex.EncodeToString(data))
	}
	return fmt.Sprintf("%s to-%s text %s", v.name, dir, data)
}

// TestGoldenFrames pins the wire encoding of every frame type: encoding must produce the committed bytes, and
// decoding the committed bytes must give the frame back. Run with -update after an intended change.
func TestGoldenFrames(t *testing.T) {
	const path = "testdata/frames.golden"
	vectors := frameVectors()
	if *update {
		var b strings.Builder
		for _, v := range vectors {
			b.WriteString(encodeVector(t, v) + "\n")
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) != len(vectors) {
		t.Fatalf("golden file has %d vectors, test has %d; run with -update", len(lines), len(vectors))
	}
	for i, v := range vectors {
		if got := encodeVector(t, v); got != lines[i] {
			t.Errorf("encoding changed:\n got %s\nwant %s", got, lines[i])
			continue
		}
		fields := strings.SplitN(lines[i], " ", 4)
		var back Frame
		if fields[2] == "binary" {
			raw, _ := hex.DecodeString(fields[3])
			back, err = DecodeBinary(raw)
		} else {
			back, err = DecodeText([]byte(fields[3]), v.dir)
		}
		if err != nil {
			t.Errorf("%s: decoding: %v", v.name, err)
			continue
		}
		if !reflect.DeepEqual(back, v.frame) {
			t.Errorf("%s: round trip:\n got %#v\nwant %#v", v.name, back, v.frame)
		}
	}
}

func TestDecodeTextDirections(t *testing.T) {
	if _, err := DecodeText([]byte(`{"type":"resize","cols":80,"rows":24,"seq":5}`), ToServer); AsError(err).Field != "seq" {
		t.Errorf("a server must reject unknown members in client frames, got %v", err)
	}
	if _, err := DecodeText([]byte(`{"type":"bogus"}`), ToServer); AsError(err).Field != "type" {
		t.Errorf("a server must reject unknown client frame types, got %v", err)
	}
	f, err := DecodeText([]byte(`{"type":"resize","cols":80,"rows":24,"seq":5,"new":1}`), ToClient)
	if err != nil || f != (Resized{Cols: 80, Rows: 24, Seq: 5}) {
		t.Errorf("a client must ignore unknown members: %#v %v", f, err)
	}
	f, err = DecodeText([]byte(`{"type":"future","x":1}`), ToClient)
	if u, ok := f.(Unknown); err != nil || !ok || u.Type != "future" {
		t.Errorf("a client must pass unknown types through: %#v %v", f, err)
	}
	if f, _ := DecodeBinary([]byte{0x7f, 1}); f.(UnknownBinary).Kind != 0x7f {
		t.Errorf("unknown binary kind: %#v", f)
	}
}

// TestAcquireFrameCarriesEveryOption checks that the acquire frame carries every acquire option, including options
// added later.
func TestAcquireFrameCarriesEveryOption(t *testing.T) {
	var o AcquireOptions
	if s := testfill.Fill(&o); len(s) > 0 {
		t.Fatalf("cannot fill %v", s)
	}
	if m := testfill.Missing(o, o.Frame(1)); len(m) > 0 {
		t.Fatalf("the acquire frame drops %v", m)
	}
}

// TestAttachOptionsCarryOverEveryField checks that the options taken from a writer's attach options (acquire, typed
// input) carry every field they share with them, including fields added later.
func TestAttachOptionsCarryOverEveryField(t *testing.T) {
	var o AttachOptions
	if s := testfill.Fill(&o); len(s) > 0 {
		t.Fatalf("cannot fill %v", s)
	}
	if m := testfill.Missing(o.Acquire(), o); len(m) > 0 {
		t.Errorf("a writer's attach does not take over the acquire options %v", m)
	}
	if m := testfill.Shared(o.InputSpec(), o); len(m) > 0 {
		t.Errorf("the typed input's recording rules drop %v", m)
	}
}
