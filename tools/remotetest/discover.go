package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// testPackage is a package with test files, found for one target platform.
type testPackage struct {
	ImportPath string
	ModuleDir  string // absolute directory of the package's module
	Dir        string // absolute package directory
	Rel        string // slash-separated directory relative to the repository root; "." for the root package
	ListError  string // reported by go list; the build step shows the full compiler error
}

// findRoot returns the repository root above dir: the nearest directory holding .git (a directory, or a file in a
// worktree).
func findRoot(dir string) (string, error) {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no repository found above %s", dir)
		}
		d = parent
	}
}

// findModules lists the directories of every Go module in the repository that git tracks or would track, so new
// modules count before their first commit and ignored scratch directories never do.
func findModules(ctx context.Context, root string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ":(glob)**/go.mod")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing modules: %w", exitDetail(err))
	}
	seen := map[string]bool{}
	var dirs []string
	for f := range strings.SplitSeq(string(out), "\x00") {
		if f == "" {
			continue
		}
		d := filepath.Join(root, filepath.FromSlash(path.Dir(f)))
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err != nil || seen[d] {
			continue // deleted in the worktree but still tracked
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs, nil
}

// listTestPackages returns the packages with test files in every module, as seen when building for goos/goarch.
func listTestPackages(ctx context.Context, root string, modules []string, goos, goarch string) ([]testPackage, error) {
	var pkgs []testPackage
	for _, mod := range modules {
		cmd := exec.CommandContext(ctx, "go", "list", "-e", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles,Error", "./...")
		cmd.Dir = mod
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go list in %s: %v\n%s", mod, err, stderr.String())
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var p struct {
				ImportPath   string
				Dir          string
				TestGoFiles  []string
				XTestGoFiles []string
				Error        *struct{ Err string }
			}
			if err := dec.Decode(&p); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, fmt.Errorf("go list in %s: %w", mod, err)
			}
			tp := testPackage{ImportPath: p.ImportPath, ModuleDir: mod, Dir: p.Dir}
			if p.Error != nil {
				if strings.Contains(p.Error.Err, "build constraints exclude all Go files") {
					continue
				}
				tp.ListError = p.Error.Err
			} else if len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 {
				continue
			}
			rel, err := filepath.Rel(root, p.Dir)
			if err != nil {
				return nil, err
			}
			tp.Rel = filepath.ToSlash(rel)
			pkgs = append(pkgs, tp)
		}
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].Rel < pkgs[j].Rel })
	return pkgs, nil
}

// rootModulePath reads the module path from the repository root's go.mod.
func rootModulePath(root string) string {
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}

// pkgFilter selects packages by directory patterns relative to the repository root, as in "./term", "vt/...", ".", or
// "./...". Full import paths under the root module are accepted too.
type pkgFilter struct {
	patterns []string
}

func newPkgFilter(spec, modulePath string) pkgFilter {
	var f pkgFilter
	for p := range strings.SplitSeq(spec, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if modulePath != "" {
			if p == modulePath || p == modulePath+"/..." {
				p = "." + strings.TrimPrefix(p, modulePath)
			} else if rest, ok := strings.CutPrefix(p, modulePath+"/"); ok {
				p = rest
			}
		}
		p = strings.TrimSuffix(filepath.ToSlash(p), "/")
		if p != "." && p != "./..." {
			p = strings.TrimPrefix(p, "./")
		}
		f.patterns = append(f.patterns, p)
	}
	return f
}

func (f pkgFilter) empty() bool { return len(f.patterns) == 0 }

func (f pkgFilter) match(rel string) bool {
	if f.empty() {
		return true
	}
	for _, p := range f.patterns {
		switch {
		case p == "./..." || p == "...":
			return true
		case strings.HasSuffix(p, "/..."):
			prefix := strings.TrimSuffix(p, "/...")
			if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
				return true
			}
		case p == rel:
			return true
		}
	}
	return false
}

// exitDetail adds a failed command's standard error to its error.
func exitDetail(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(ee.Stderr))
	}
	return err
}
