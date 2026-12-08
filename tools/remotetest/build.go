package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// builder cross-compiles into a local staging directory that mirrors the repository layout.
type builder struct {
	root  string
	stage string
	goos  string
	arch  string
	nice  string // path of nice, or empty to build at normal priority
	host  *buildHost
}

func newBuilder(root, stage, goos, goarch string) *builder {
	b := &builder{root: root, stage: stage, goos: goos, arch: goarch}
	if p, err := exec.LookPath("nice"); err == nil {
		b.nice = p
	}
	return b
}

func (b *builder) exe() string {
	if b.goos == "windows" {
		return ".exe"
	}
	return ""
}

// built is a compiled test binary staged for upload, with the content key that decides whether it must run again.
type built struct {
	pkg     testPackage
	binary  string // file name inside the package's staged directory
	hash    string // sha256 of the binary and its testdata
	output  string // compiler output when the build failed
	success bool
}

// buildTests compiles the test binary of every package, at most jobs at a time, and copies each package's testdata
// directory next to its binary.
func (b *builder) buildTests(ctx context.Context, pkgs []testPackage, jobs int) []built {
	out := make([]built, len(pkgs))
	sem := make(chan struct{}, max(1, jobs))
	var wg sync.WaitGroup
	for i, p := range pkgs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = b.buildTest(ctx, p)
		})
	}
	wg.Wait()
	return out
}

func (b *builder) buildTest(ctx context.Context, p testPackage) built {
	name := path.Base(p.Rel)
	if p.Rel == "." {
		name = "root"
	}
	r := built{pkg: p, binary: name + ".test" + b.exe()}
	dir := filepath.Join(b.stage, filepath.FromSlash(p.Rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.output = err.Error()
		return r
	}
	bin := filepath.Join(dir, r.binary)
	if out, err := b.goCmd(ctx, p.ModuleDir, bin, "test", "-c", "-trimpath", p.ImportPath); err != nil {
		r.output = out + err.Error() + "\n"
		if p.ListError != "" && !strings.Contains(out, p.ListError) {
			r.output = p.ListError + "\n" + r.output
		}
		return r
	}
	h := sha256.New()
	if err := hashFile(h, bin); err != nil {
		r.output = err.Error()
		return r
	}
	if err := copyTree(filepath.Join(p.Dir, "testdata"), filepath.Join(dir, "testdata"), h); err != nil {
		r.output = "copying testdata: " + err.Error()
		return r
	}
	r.hash = hex.EncodeToString(h.Sum(nil))
	r.success = true
	return r
}

// buildBinary compiles a main package of the module in moduleDir to the staged path rel and returns its hash. flags go
// to go build before the package.
func (b *builder) buildBinary(ctx context.Context, moduleDir, pkg, rel string, flags ...string) (string, error) {
	dst := filepath.Join(b.stage, filepath.FromSlash(rel)) + b.exe()
	args := append(append([]string{"build", "-trimpath"}, flags...), pkg)
	if out, err := b.goCmd(ctx, moduleDir, dst, args...); err != nil {
		return "", fmt.Errorf("building %s: %v\n%s", pkg, err, out)
	}
	h := sha256.New()
	if err := hashFile(h, dst); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// goCmd runs a go build command in dir whose last argument is the package, inserting "-o out" before it.
func (b *builder) goCmd(ctx context.Context, dir, out string, args ...string) (string, error) {
	args = append(args[:len(args)-1:len(args)-1], "-o", out, args[len(args)-1])
	if b.host != nil {
		return b.host.goCmd(ctx, b, dir, out, args)
	}
	name := "go"
	if b.nice != "" {
		args = append([]string{"-n", "10", "go"}, args...)
		name = b.nice
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+b.goos, "GOARCH="+b.arch, "CGO_ENABLED=0")
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func hashFile(h io.Writer, name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(h, f)
	return err
}

// copyTree copies the regular files below src to dst, following symbolic links, and feeds their relative paths and
// contents to h. A missing src is not an error.
func copyTree(src, dst string, h io.Writer) error {
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%s: symbolic links to directories are not supported in testdata", p)
			}
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		fmt.Fprintf(h, "\x00%s\x00", filepath.ToSlash(rel))
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// writeTarball packs dir into a gzip-compressed tar file at dst, with slash-separated names relative to dir.
func writeTarball(dir, dst string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	zw, err := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err != nil {
		f.Close()
		return err
	}
	tw := tar.NewWriter(zw)
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(tw, in)
		return err
	})
	for _, closeErr := range []error{walkErr, tw.Close(), zw.Close(), f.Close()} {
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

// cacheKey combines everything that decides a package's outcome on a target.
func cacheKey(target, binHash, wispHash string, m *manifest) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "target=%s\nbinary=%s\nwisp=%s\nrun=%s\ntimeout=%s\nshort=%v\n", target, binHash, wispHash, m.Run, m.Timeout, m.Short)
	if m.Count > 1 {
		fmt.Fprintf(&b, "count=%d\n", m.Count)
	}
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:])
}
