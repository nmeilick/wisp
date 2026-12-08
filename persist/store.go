package persist

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// Defaults for Options fields left at zero.
const (
	DefaultMaxSessions = 100
	DefaultMaxAge      = 30 * 24 * time.Hour
	DefaultMaxBytes    = 64 << 20
	DefaultMaxHistory  = 10000
)

// SubDir is the directory under the realm's state directory that holds the files when Options.Dir is empty.
const SubDir = "ended"

// Options configure a [Store]. Every field is optional. For the bounds, zero means the default and a negative value
// turns the bound off.
type Options struct {
	// Dir holds the files; empty means SubDir in the realm's state directory.
	Dir string
	// MaxSessions is the most sessions kept; the ones that ended longest ago go first.
	MaxSessions int
	// MaxAge drops sessions that ended longer ago than this.
	MaxAge time.Duration
	// MaxBytes bounds the files' total size; a session whose file alone is larger is not kept.
	MaxBytes int64
	// MaxHistory is the most scrollback rows kept of each session.
	MaxHistory int
	// Limits bound the views of restored sessions; the zero value means api.DefaultLimits.
	Limits api.Limits
	Logger *slog.Logger
	// Now is the clock for ages; nil means time.Now.
	Now func() time.Time
}

// Store keeps ended sessions in files; it is the service.Persister of package service. Create it with [New] and pass
// it as service.Config.Persister; nothing touches the disk before the manager calls Restore.
type Store struct {
	o   Options
	log *slog.Logger

	mu    sync.Mutex
	dir   string // set by Restore
	files map[api.ID]file
}

// file is one kept session as the bounds see it.
type file struct {
	size  int64
	ended time.Time
}

// New returns a store with the options.
func New(o Options) *Store {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Limits == (api.Limits{}) {
		o.Limits = api.DefaultLimits()
	}
	o.MaxSessions = bound(o.MaxSessions, DefaultMaxSessions)
	o.MaxAge = bound(o.MaxAge, DefaultMaxAge)
	o.MaxBytes = bound(o.MaxBytes, DefaultMaxBytes)
	o.MaxHistory = bound(o.MaxHistory, DefaultMaxHistory)
	return &Store{o: o, log: o.Logger, files: map[api.ID]file{}}
}

// bound applies the zero and negative conventions: zero is the default, negative is no bound (0 internally).
func bound[T int | int64 | time.Duration](v, def T) T {
	switch {
	case v == 0:
		return def
	case v < 0:
		return 0
	}
	return v
}

// Dir returns the directory of the files, or "" before Restore.
func (s *Store) Dir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

// Restored is a kept session that Restore brings back: Session answers for it, and Info is its session object.
type Restored struct {
	Session Session
	Info    api.SessionInfo
}

// Session is a restored session as the manager runs it: an ended wisp.Session that can be stopped and closed (both do
// nothing) and given another number when its own is taken.
type Session interface {
	wisp.Session
	StopWith(ctx context.Context, o api.StopOptions, reason api.EndedBy) error
	Close() error
	Renumber(number int)
}

// Restore opens the directory (Options.Dir, else SubDir in stateDir), reads the kept sessions, drops the ones past
// the bounds, and returns the rest by number. Files it cannot read (damaged, or written by another format version)
// are left alone and logged.
func (s *Store) Restore(_ context.Context, stateDir string) ([]Restored, error) {
	dir := s.o.Dir
	if dir == "" {
		if stateDir == "" {
			return nil, errors.New("persist: no directory: the manager has no realm and Options.Dir is empty")
		}
		dir = filepath.Join(stateDir, SubDir)
	}
	if err := makeDir(dir); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	type loaded struct {
		data []byte
		rec  *record
	}
	var found []loaded
	files := map[api.ID]file{}
	for _, de := range ents {
		name := de.Name()
		path := filepath.Join(dir, name)
		if strings.HasPrefix(name, tempPrefix) {
			_ = os.Remove(path) // a write that a crash interrupted
			continue
		}
		id, ok := strings.CutSuffix(name, suffix)
		if !ok || !de.Type().IsRegular() {
			continue
		}
		data, err := readFile(path)
		var r *record
		if err == nil {
			r, err = decode(data)
		}
		if err == nil && r.Info.ID != api.ID(id) {
			err = fmt.Errorf("%w: the file name does not match session %s", errFormat, r.Info.ID)
		}
		if err != nil {
			s.log.Warn("skipping a saved session that cannot be read", "file", path, "err", err)
			continue
		}
		if r.Info.Process.Ended.IsZero() {
			data = s.stampEnd(dir, path, data, r)
		}
		files[r.Info.ID] = file{size: int64(len(data)), ended: endedAt(r)}
		found = append(found, loaded{data, r})
	}

	s.mu.Lock()
	s.dir, s.files = dir, files
	s.pruneLocked()
	var out []Restored
	for _, l := range found {
		if _, ok := s.files[l.rec.Info.ID]; ok {
			sess, err := newSession(l.data, l.rec, s.o.Limits)
			if err != nil {
				s.log.Warn("skipping a saved session that cannot be read", "session", l.rec.Info.ID, "err", err)
				continue
			}
			out = append(out, Restored{Session: sess, Info: l.rec.Info})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b Restored) int { return cmp.Compare(a.Info.Number, b.Info.Number) })
	return out, nil
}

// stampEnd gives a kept session without a recorded end time one, so the manager's retention counts from the same time
// at every restore: when the file was saved, else now. It writes the time back to the file and returns the file's new
// contents; when that fails, the session keeps the time until the manager ends.
func (s *Store) stampEnd(dir, path string, data []byte, r *record) []byte {
	p := *r.Info.Process
	p.Ended = r.Saved
	if p.Ended.IsZero() {
		p.Ended = s.o.Now()
	}
	r.Info.Process = &p
	stamped, err := encode(r)
	if err != nil {
		s.log.Warn("recording the end time of a saved session failed", "file", path, "err", err)
		return data
	}
	tmp, err := writeTemp(dir, stamped)
	if err == nil {
		if err = os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err != nil {
		s.log.Warn("recording the end time of a saved session failed", "file", path, "err", err)
	}
	return stamped
}

// Ended saves an ended session, replacing what was kept of it before. A session that is locked when it ends is not
// kept: its screen stays out of a file that the lock's tokens do not protect.
func (s *Store) Ended(ctx context.Context, sess wisp.Session, in api.SessionInfo) error {
	if !in.ID.Valid(api.KindSession) {
		return fmt.Errorf("persist: bad session id %q", in.ID)
	}
	s.mu.Lock()
	dir := s.dir
	s.mu.Unlock()
	if dir == "" {
		return errors.New("persist: the store was not restored")
	}
	if in.Locked {
		s.log.Debug("not keeping a locked session", "session", in.ID)
		return s.Removed(ctx, in.ID)
	}
	ctx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	r, err := capture(ctx, sess, in, s.o.MaxHistory)
	if err != nil {
		return errors.Join(fmt.Errorf("persist: reading the final screen: %w", err), s.Removed(ctx, in.ID))
	}
	r.Saved = s.o.Now()
	data, err := encode(r)
	if err != nil {
		return err
	}
	if s.o.MaxBytes > 0 && int64(len(data)) > s.o.MaxBytes {
		return errors.Join(fmt.Errorf("persist: session %s needs %d bytes, more than the store's limit of %d", in.ID,
			len(data), s.o.MaxBytes), s.Removed(ctx, in.ID))
	}
	tmp, err := writeTemp(dir, data)
	if err != nil {
		return fmt.Errorf("persist: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Rename(tmp, s.path(in.ID)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("persist: %w", err)
	}
	s.files[in.ID] = file{size: int64(len(data)), ended: endedAt(r)}
	s.pruneLocked()
	return nil
}

// captureTimeout bounds reading a session's final picture, so a session that stops answering cannot hold up the
// manager's events.
const captureTimeout = 10 * time.Second

// Removed deletes the file of a session that left the manager or runs again.
func (s *Store) Removed(_ context.Context, id api.ID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[id]; !ok {
		return nil
	}
	delete(s.files, id)
	return s.deleteLocked(id)
}

func (s *Store) path(id api.ID) string { return filepath.Join(s.dir, string(id)+suffix) }

func (s *Store) deleteLocked(id api.ID) error {
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// pruneLocked deletes the files past the bounds, the sessions that ended longest ago first.
func (s *Store) pruneLocked() {
	type kept struct {
		id api.ID
		file
	}
	all := make([]kept, 0, len(s.files))
	for id, f := range s.files {
		all = append(all, kept{id, f})
	}
	slices.SortFunc(all, func(a, b kept) int {
		return cmp.Or(b.ended.Compare(a.ended), strings.Compare(string(a.id), string(b.id)))
	})
	now := s.o.Now()
	var total int64
	for i, k := range all {
		total += k.size
		over := (s.o.MaxSessions > 0 && i >= s.o.MaxSessions) ||
			(s.o.MaxAge > 0 && now.Sub(k.ended) > s.o.MaxAge) ||
			(s.o.MaxBytes > 0 && total > s.o.MaxBytes)
		if !over {
			continue
		}
		total -= k.size
		delete(s.files, k.id)
		if err := s.deleteLocked(k.id); err != nil {
			s.log.Warn("deleting a kept session past the store's bounds failed", "session", k.id, "err", err)
		} else {
			s.log.Debug("dropped a kept session past the store's bounds", "session", k.id)
		}
	}
}

// endedAt is when the session ended, or when it was saved if the session object lacks the time.
func endedAt(r *record) time.Time {
	if t := r.Info.Process.Ended; !t.IsZero() {
		return t
	}
	return r.Saved
}

// readFile reads a file of at most maxRecord bytes; anything larger cannot be a file this store wrote.
func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRecord {
		return nil, fmt.Errorf("%w: larger than %d bytes", errFormat, maxRecord)
	}
	return data, nil
}

// writeTemp writes data to a new private file in dir, synced, and returns its path.
func writeTemp(dir string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	fail := func(err error) (string, error) {
		f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := makePrivate(f, path); err != nil {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// Clear deletes the kept sessions in SubDir of stateDir and returns how many it deleted: a manager that starts without
// persistence starts clean. Other files are left alone, and a missing directory deletes nothing.
func Clear(stateDir string) (int, error) {
	dir := filepath.Join(stateDir, SubDir)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, de := range ents {
		name := de.Name()
		if !de.Type().IsRegular() || !strings.HasSuffix(name, suffix) && !strings.HasPrefix(name, tempPrefix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			errs = append(errs, err)
			continue
		}
		if strings.HasSuffix(name, suffix) {
			n++
		}
	}
	return n, errors.Join(errs...)
}
