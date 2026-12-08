package service

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
)

const (
	// quotaRewalk is how often the recording directory is counted again in the background, which corrects the
	// running count for files removed or changed by others.
	quotaRewalk = 3 * time.Minute
	// quotaRecount is how old the count must be before a refusal asks for a new one, so recordings start again soon
	// after someone made room, while refused clients cannot make the manager walk the directory over and over.
	quotaRecount = 30 * time.Second
	// minFileBytes is what every file counts for against the quota at least, so many tiny files cannot hide under it.
	minFileBytes = 4 << 10
)

// recordQuota keeps a running count of the bytes in the recording directory, so the quota check before every new
// recording is a read and no session ever waits for the directory to be walked. A walk in the background counts the
// directory when the manager starts (after adoption) and every quotaRewalk; between walks, every recording segment
// that closes inside the directory adds its size. A segment that closes during a walk may count twice until the next
// walk, which errs on the side of refusing.
type recordQuota struct {
	dir   string
	limit int64
	log   *slog.Logger
	ready chan struct{} // closed once the first walk finished
	kick  chan struct{}

	mu      sync.Mutex
	used    int64
	counted bool  // a walk succeeded
	err     error // the last walk's error
	walking bool
	during  int64     // what segments added while the running walk counts
	walked  time.Time // when the last walk finished
}

// newRecordQuota returns the quota of dir, or nil when there is none to keep.
func newRecordQuota(dir string, limit int64, log *slog.Logger) *recordQuota {
	if dir == "" || limit <= 0 {
		return nil
	}
	return &recordQuota{dir: dir, limit: limit, log: log, ready: make(chan struct{}), kick: make(chan struct{}, 1)}
}

// run counts the directory now, then every quotaRewalk and when a refusal asks, until quit closes.
func (q *recordQuota) run(quit <-chan struct{}) {
	t := time.NewTicker(quotaRewalk)
	defer t.Stop()
	for {
		q.walk()
		select {
		case <-quit:
			return
		case <-t.C:
		case <-q.kick:
		}
	}
}

func (q *recordQuota) walk() {
	q.mu.Lock()
	q.walking, q.during = true, 0
	q.mu.Unlock()
	total, err := dirBytes(q.dir)
	q.mu.Lock()
	if err == nil {
		q.used, q.counted = total+q.during, true
	} else {
		q.log.Warn("cannot count the recording directory for its quota", "dir", q.dir, "err", err)
	}
	q.err, q.walking, q.walked = err, false, time.Now()
	q.mu.Unlock()
	select {
	case <-q.ready:
	default:
		close(q.ready)
	}
}

// add counts a recording segment that closed, when its file lies in the directory.
func (q *recordQuota) add(seg api.Segment) {
	if q == nil || !record.Inside(q.dir, seg.Path) {
		return
	}
	n := max(seg.Bytes, minFileBytes)
	q.mu.Lock()
	q.used += n
	if q.walking {
		q.during += n
	}
	q.mu.Unlock()
}

// check refuses a new recording into path (empty: a file the recorder names in the directory) while the directory
// holds the quota or more. Only before the first count finished does it wait, for as long as ctx allows.
func (q *recordQuota) check(ctx context.Context, path string) error {
	if q == nil || path != "" && !record.Inside(q.dir, path) {
		return nil
	}
	select {
	case <-q.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	q.mu.Lock()
	used, counted, err, walked := q.used, q.counted, q.err, q.walked
	q.mu.Unlock()
	if counted && used < q.limit {
		return nil
	}
	if time.Since(walked) >= quotaRecount {
		select {
		case q.kick <- struct{}{}:
		default:
		}
	}
	if !counted {
		return api.Errorf(api.CodeInternal, "cannot measure the recording directory: %v", err)
	}
	return api.Errorf(api.CodeLimit, "the recording directory holds %d bytes, at or over its quota of %d; "+
		"remove old recordings first", used, q.limit)
}

// dirBytes adds up the sizes of the regular files under dir, each at least minFileBytes. dir itself may be a
// symbolic link (a recording directory moved to another disk); links under it are not followed.
func dirBytes(dir string) (int64, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil // removed meanwhile
		}
		total += max(fi.Size(), minFileBytes)
		return nil
	})
	return total, err
}
