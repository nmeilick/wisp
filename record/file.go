package record

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// maxNameTries bounds the search for a free segment number.
const maxNameTries = 10000

// target is where a recording's files go. Every file is opened through an os.Root of dir, so neither a ".." nor a
// symbolic link can lead a file outside it.
type target struct {
	dir string
	// first is the file name (relative to dir) of the first segment the caller chose; empty numbers every segment.
	first string
	// stem and ext form numbered names: stem-N.ext.
	stem, ext string
	// exclusive refuses a first file that exists already instead of replacing it: a path a client chose inside the
	// recording directory, which needs no record.file action, so it must not empty another recording there.
	exclusive bool
}

// resolveTarget applies the path policy: an empty path numbers files in the recording directory; a path inside that
// directory is allowed when no file has its name yet; any other path needs allowOutside, which the caller grants
// when the client holds the record.file action, and replaces an existing regular file of the user's.
func resolveTarget(dir, base, path string, format api.RecordFormat, allowOutside bool) (target, error) {
	if path == "" {
		if dir == "" {
			return target{}, api.Invalid("path", "this server has no recording directory; give an absolute path")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return target{}, api.Errorf(api.CodeInternal, "cannot create the recording directory: %v", err)
		}
		return target{dir: dir, stem: base, ext: "." + string(format)}, nil
	}
	if !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return target{}, api.Invalid("path", "must be an absolute path on the server")
	}
	path = filepath.Clean(path)
	t := target{dir: filepath.Dir(path), first: filepath.Base(path)}
	if dir != "" {
		if rel, ok := within(dir, path); ok {
			t = target{dir: dir, first: rel, exclusive: true}
		}
	}
	if t.dir != dir && !allowOutside {
		return target{}, api.Errorf(api.CodeForbidden, "writing a recording outside the recording directory needs a server that allows it and the record.file action")
	}
	t.ext = filepath.Ext(t.first)
	t.stem = strings.TrimSuffix(t.first, t.ext)
	return t, nil
}

// Inside reports whether path, a recording path a client chose, lies inside the recording directory dir, where the
// recorder opens it through dir without the record.file action: an absolute path strictly below dir after
// cleaning. Symbolic links are not followed here; the recorder opens such a path through an os.Root of dir, which
// does not let them lead outside it.
func Inside(dir, path string) bool {
	if dir == "" || !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return false
	}
	_, ok := within(dir, filepath.Clean(path))
	return ok
}

// within returns path relative to dir when path lies strictly inside dir.
func within(dir, path string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(dir), path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// Recording files are opened for reading too, so a later image that lost a recording's state can still read the
// file's header and end it in its format (Recorder.Abandon).

// openSegment creates segment n (from 1) or the next free number after it, readable only by the user. It returns
// the file, its full path, the number used, and whether this call created the file.
func (t target) openSegment(n int) (*os.File, string, int, bool, error) {
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return nil, "", 0, false, api.Errorf(api.CodeInternal, "cannot open the directory %s: %v", t.dir, err)
	}
	defer root.Close()
	if n == 1 && t.first != "" && t.exclusive {
		f, err := root.OpenFile(t.first, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return nil, "", 0, false, api.Errorf(api.CodeExists,
				"%s exists; a recording inside the recording directory never replaces a file", filepath.Join(t.dir, t.first))
		}
		if err != nil {
			return nil, "", 0, false, api.Errorf(api.CodeInternal, "cannot create %s: %v", filepath.Join(t.dir, t.first), err)
		}
		return t.finish(f, t.first, 1, true)
	}
	if n == 1 && t.first != "" {
		f, created, err := openReplacing(root, t.first)
		if err != nil {
			return nil, "", 0, false, err
		}
		return t.finish(f, t.first, 1, created)
	}
	for range maxNameTries {
		name := t.stem + "-" + strconv.Itoa(n) + t.ext
		f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			n++
			continue
		}
		if err != nil {
			return nil, "", 0, false, api.Errorf(api.CodeInternal, "cannot create %s: %v", filepath.Join(t.dir, name), err)
		}
		return t.finish(f, name, n, true)
	}
	return nil, "", 0, false, api.Errorf(api.CodeInternal, "no free file name for %s in %s", t.stem+t.ext, t.dir)
}

func (t target) finish(f *os.File, name string, n int, created bool) (*os.File, string, int, bool, error) {
	full := filepath.Join(t.dir, name)
	if err := makePrivate(f, full); err != nil {
		f.Close()
		if created {
			os.Remove(full)
		}
		return nil, "", 0, false, api.Errorf(api.CodeInternal, "cannot make %s private: %v", full, err)
	}
	return f, full, n, created, nil
}

// openReplacing opens name for writing, creating it or emptying an existing regular file the user owns. It refuses
// anything else that already has the name, such as a symbolic link or a device.
func openReplacing(root *os.Root, name string) (*os.File, bool, error) {
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		return f, true, nil
	}
	full := filepath.Join(root.Name(), name)
	if !errors.Is(err, fs.ErrExist) {
		return nil, false, api.Errorf(api.CodeInternal, "cannot create %s: %v", full, err)
	}
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, false, api.Errorf(api.CodeInternal, "cannot inspect %s: %v", full, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, false, api.Invalid("path", "%s exists and is not a regular file", full)
	}
	// openNoBlock keeps a FIFO swapped in after the check from blocking the open.
	f, err = root.OpenFile(name, os.O_RDWR|openNoBlock, 0)
	if err != nil {
		return nil, false, api.Errorf(api.CodeInternal, "cannot open %s: %v", full, err)
	}
	// Empty the file only once it is known to be the one inspected, not something swapped in meanwhile.
	if st, err := f.Stat(); err != nil || !os.SameFile(fi, st) {
		f.Close()
		return nil, false, api.Invalid("path", "%s changed while it was opened", full)
	}
	if !ownedByUser(f, fi) {
		f.Close()
		return nil, false, api.Invalid("path", "%s exists and belongs to another user", full)
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, false, api.Errorf(api.CodeInternal, "cannot empty %s: %v", full, err)
	}
	return f, false, nil
}
