package holder_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/internal/testfill"
	"github.com/nmeilick/wisp/record"
)

// recHost is a session host that writes the requests it gets to a file, one JSON line each, and answers them with
// harmless options or not at all. It runs in the holder's process.
type recHost struct {
	holder.Host
	file string
	mu   sync.Mutex
}

type recLine struct {
	Name  string         `json:"name"`
	Value jsontext.Value `json:"value"`
}

var errRecorded = errors.New("recorded")

func (h *recHost) keep(name string, v any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, err := api.Encode(v)
	if err != nil {
		panic(err)
	}
	line, _ := api.Encode(recLine{Name: name, Value: data})
	f, err := os.OpenFile(h.file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	f.Write(append(line, '\n'))
}

func (h *recHost) Patch(_ context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	h.keep("SessionPatch", p)
	return api.SessionInfo{}, errRecorded
}
func (h *recHost) Screen(_ context.Context, v api.ViewSpec) (api.Screen, error) {
	h.keep("ViewSpec", v)
	return api.Screen{}, errRecorded
}
func (h *recHost) Wait(_ context.Context, u api.Until) (api.WaitResult, error) {
	h.keep("Until", u)
	return api.WaitResult{}, errRecorded
}
func (h *recHost) Input(_ context.Context, b api.Batch) (api.InputResult, error) {
	h.keep("Batch", b)
	return api.InputResult{}, errRecorded
}
func (h *recHost) Stop(_ context.Context, o api.StopOptions) error {
	h.keep("StopOptions", o)
	return errRecorded
}
func (h *recHost) Respawn(_ context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	h.keep("RespawnOptions", o)
	return api.SessionInfo{}, errRecorded
}
func (h *recHost) Remove(_ context.Context, o api.RemoveOptions) error {
	h.keep("RemoveOptions", o)
	return errRecorded
}
func (h *recHost) Ack(_ context.Context, a api.Ack) (api.SessionInfo, error) {
	h.keep("Ack", a)
	return api.SessionInfo{}, errRecorded
}
func (h *recHost) Commands(_ context.Context, q api.CommandsQuery) ([]api.Command, error) {
	h.keep("CommandsQuery", q)
	return nil, errRecorded
}
func (h *recHost) PutAlert(_ context.Context, a api.Alert) error {
	h.keep("Alert", a)
	return errRecorded
}
func (h *recHost) StartRecording(_ context.Context, s api.RecordingSpec) (api.Recording, error) {
	h.keep("RecordingSpec", s)
	return api.Recording{}, errRecorded
}
func (h *recHost) MarkRecording(_ context.Context, m api.MarkRequest) error {
	h.keep("MarkRequest", m)
	return errRecorded
}
func (h *recHost) Feed(_ context.Context, o api.FeedOptions) (wisp.Feed, error) {
	h.keep("FeedOptions", o)
	return nil, errRecorded
}
func (h *recHost) Lease(_ context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	h.keep("LeaseOptions", o)
	return nil, errRecorded
}
func (h *recHost) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	h.keep("AttachOptions", o)
	a, err := h.Host.Attach(ctx, api.AttachOptions{})
	if err != nil {
		return nil, err
	}
	return &recHostAttachment{Attachment: a, h: h}, nil
}

type recHostAttachment struct {
	wisp.Attachment
	h *recHost
}

func (a *recHostAttachment) Send(ctx context.Context, f api.Frame) error {
	if acq, ok := f.(api.Acquire); ok {
		a.h.keep("Acquire", acq)
		f = api.Acquire{ID: acq.ID}
	}
	return a.Attachment.Send(ctx, f)
}

// TestHolderCarriesEveryField sends requests with every field set from a manager to a holder, and checks that the
// session host in the holder's process gets every field, including fields added later.
func TestHolderCarriesEveryField(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rec.jsonl")
	spec := shellSpec(t)
	spec.Meta = map[string]string{"holder-test": "rec", "holder-rec": file}
	s := spawn(t, holder.Params{Spec: spec})
	m := mustAdopt(t, s, 0, nil)
	sess := m.conn.Session()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var sent []any
	// The holder checks a stream's open: its options take values it knows, in combinations it allows.
	use := []any{api.InputRef{Seq: 7}, api.RoleWriter, api.OnSlowRetain, api.SecretsSeal,
		api.Colors{Fg: api.RGB(1, 2, 3), Bg: api.RGB(4, 5, 6)}}
	sealKey, _, err := record.NewSealKeys()
	if err != nil {
		t.Fatal(err)
	}
	send := func(v any, call func() error) {
		t.Helper()
		if skipped := testfill.Fill(v, use...); len(skipped) > 0 {
			t.Fatalf("cannot fill %v", skipped)
		}
		if o, ok := v.(*api.AttachOptions); ok {
			o.Respawn = false   // not with a writer
			o.Passwords = false // not with secrets
			o.Frames = []string{"output"}
			o.SealKey = sealKey
		}
		_ = call() // the host answers most requests with an error, after it kept them
		sent = append(sent, v)
	}
	var (
		patch api.SessionPatch
		view  api.ViewSpec
		until api.Until
		batch api.Batch
		stop  api.StopOptions
		resp  api.RespawnOptions
		rm    api.RemoveOptions
		ack   api.Ack
		cq    api.CommandsQuery
		alert api.Alert
		rspec api.RecordingSpec
		mark  api.MarkRequest
		feed  api.FeedOptions
		lease api.LeaseOptions
		att   api.AttachOptions
		acq   api.AcquireOptions
	)
	send(&patch, func() error { _, err := sess.Patch(ctx, patch); return err })
	send(&view, func() error { _, err := sess.Screen(ctx, view); return err })
	send(&until, func() error { _, err := sess.Wait(ctx, until); return err })
	send(&batch, func() error { _, err := sess.Input(ctx, batch); return err })
	send(&stop, func() error { return sess.Stop(ctx, stop) })
	send(&resp, func() error { _, err := sess.Respawn(ctx, resp); return err })
	send(&rm, func() error { return sess.Remove(ctx, rm) })
	send(&ack, func() error { _, err := sess.Ack(ctx, ack); return err })
	send(&cq, func() error { _, err := sess.Commands(ctx, cq); return err })
	send(&alert, func() error { return sess.PutAlert(ctx, alert) })
	send(&rspec, func() error { _, err := sess.StartRecording(ctx, rspec); return err })
	send(&mark, func() error { return sess.MarkRecording(ctx, mark) })
	send(&feed, func() error { _, err := sess.Feed(ctx, feed); return err })
	send(&lease, func() error { _, err := sess.Lease(ctx, lease); return err })
	var a wisp.Attachment
	var attErr error
	send(&att, func() error { a, attErr = sess.Attach(ctx, att); return attErr })
	if attErr != nil {
		t.Fatalf("attach: %v", attErr)
	}
	defer a.Close(ctx)
	send(&acq, func() error { _, err := a.Acquire(ctx, acq); return err })

	got := readRec(t, file)
	for _, p := range sent {
		want := reflect.ValueOf(p).Elem().Interface()
		name := reflect.TypeOf(want).Name()
		if name == "AcquireOptions" {
			var fr api.Acquire
			if err := api.Decode(got["Acquire"], &fr); err != nil {
				t.Errorf("the host got no acquire frame: %v", err)
			} else if miss := testfill.Missing(want, fr); len(miss) > 0 {
				t.Errorf("the acquire frame drops %v", miss)
			}
			continue
		}
		raw, ok := got[name]
		if !ok {
			t.Errorf("the host got no %s", name)
			continue
		}
		back := reflect.New(reflect.TypeOf(want))
		if err := api.Decode(raw, back.Interface()); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, d := range testfill.Diff(want, back.Elem().Interface()) {
			t.Errorf("%s", d)
		}
	}
	// The fields set aside above, on a viewer that they go with.
	viewer := api.AttachOptions{Role: api.RoleViewer, Respawn: true, Input: true, Passwords: true}
	v, err := sess.Attach(ctx, viewer)
	if err != nil {
		t.Fatalf("attach a viewer: %v", err)
	}
	defer v.Close(ctx)
	var back api.AttachOptions
	if err := api.Decode(readRec(t, file)["AttachOptions"], &back); err != nil {
		t.Fatal(err)
	}
	for _, d := range testfill.Diff(viewer, back) {
		t.Errorf("%s", d)
	}
}

// readRec reads what the recording host kept, the last request of each name.
func readRec(t *testing.T, file string) map[string]jsontext.Value {
	t.Helper()
	got := map[string]jsontext.Value{}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var l recLine
		if err := api.Decode(sc.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		got[l.Name] = l.Value
	}
	return got
}
