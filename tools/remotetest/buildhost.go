package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// buildBase is the directory on a build host that holds synced repositories, the Go caches, and per-run staging
// directories. Other tools that build on the same host share its caches.
const buildBase = "/tmp/wisp-go"

// buildBaseScript creates the build directory and refuses one that another user owns or that is a symbolic link, since
// whoever controls it could swap the binaries this tool uploads and runs. It also deletes staging directories that runs
// killed outright left behind.
const buildBaseScript = `b=` + buildBase + `; mkdir -m 700 -p "$b/stage" && ` +
	`if [ -L "$b" ] || [ ! -O "$b" ] || [ -L "$b/stage" ] || [ ! -O "$b/stage" ]; then echo "$b is not a directory owned by $(id -un)" >&2; exit 1; fi && ` +
	`find "$b/stage" -mindepth 1 -maxdepth 1 -mmin +720 -exec rm -rf {} +`

// buildHost compiles on another machine over SSH instead of locally. The machine needs go (which fetches the local Go
// version through GOTOOLCHAIN), rsync, and flock. The repository is synced to root there, each binary is built into
// stage there and then copied into the local staging directory, so hashing, caching, and uploading work exactly as for
// local builds.
type buildHost struct {
	r     *remote
	root  string // the repository on the build host
	stage string // this run's staging directory on the build host
	env   string // shell assignments for remote go commands
}

// newBuildHost opens a connection to host, syncs the repository at root to it, and prepares a staging directory for
// run. Call close when done.
func newBuildHost(ctx context.Context, host, root, run, controlDir string) (*buildHost, error) {
	goVersion, err := exec.CommandContext(ctx, "go", "env", "GOVERSION").Output()
	if err != nil {
		return nil, fmt.Errorf("reading the local Go version: %w", exitDetail(err))
	}
	h := &buildHost{
		r:     newRemote(target{name: "build", host: host}, controlDir, os.Stderr),
		root:  buildBase + "/src/" + filepath.Base(root),
		stage: buildBase + "/stage/" + run,
		env: fmt.Sprintf("export GOPATH=%[1]s GOMODCACHE=%[1]s/mod GOCACHE=%[1]s/cache GOTOOLCHAIN=%[2]s CGO_ENABLED=0",
			buildBase, shQuote(strings.TrimSpace(string(goVersion)))),
	}
	if err := h.r.connect(ctx); err != nil {
		return nil, err
	}
	if _, err := h.r.output(ctx, buildBaseScript+" && mkdir -p "+shQuote(h.root)+" "+shQuote(h.stage)); err != nil {
		h.close()
		return nil, err
	}
	// Git data, node_modules, test binaries, bin/, .env, and Makefile.local stay out of the synced tree. Runs for several
	// targets at once sync the same tree; the lock keeps one sync from deleting another's temporary files.
	sync := exec.CommandContext(ctx, "rsync", "-a", "--delete", "--exclude", ".git", "--exclude", "node_modules",
		"--exclude", "*.test", "--exclude", "/bin/", "--exclude", "/.env", "--exclude", "/Makefile.local", "-e", "ssh "+strings.Join(h.r.commonOpts(), " "),
		"--rsync-path", "flock "+shQuote(h.root+".lock")+" rsync", root+"/", host+":"+h.root+"/")
	if out, err := sync.CombinedOutput(); err != nil {
		h.close()
		return nil, fmt.Errorf("syncing the repository to %s: %v\n%s", host, err, out)
	}
	return h, nil
}

// goCmd runs a go command on the build host. dir and every argument below the local repository or staging directory
// are mapped to their remote counterparts; the file out is copied back afterwards.
func (h *buildHost) goCmd(ctx context.Context, b *builder, dir, out string, args []string) (string, error) {
	mapPath := func(p string) (string, bool) {
		for _, m := range [][2]string{{b.stage, h.stage}, {b.root, h.root}} {
			if rel, err := filepath.Rel(m[0], p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && filepath.IsAbs(p) {
				return path.Join(m[1], filepath.ToSlash(rel)), true
			}
		}
		return p, false
	}
	rdir, ok := mapPath(dir)
	if !ok {
		return "", fmt.Errorf("%s is outside the repository", dir)
	}
	rout, ok := mapPath(out)
	if !ok {
		return "", fmt.Errorf("%s is outside the staging directory", out)
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		m, _ := mapPath(a)
		quoted[i] = shQuote(m)
	}
	script := fmt.Sprintf("%s GOOS=%s GOARCH=%s; mkdir -p %s && cd %s && exec nice -n 10 go %s",
		h.env, shQuote(b.goos), shQuote(b.arch), shQuote(path.Dir(rout)), shQuote(rdir), strings.Join(quoted, " "))
	cmd := exec.CommandContext(ctx, "ssh", append(h.r.sshArgs(), script)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), err
	}
	if err := h.download(ctx, rout, out); err != nil {
		return string(output), err
	}
	return string(output), nil
}

// download copies a file from the build host, creating the local directory as go build would.
func (h *buildHost) download(ctx context.Context, remotePath, local string) error {
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return err
	}
	args := append(h.r.commonOpts(), "-o", "ControlMaster=auto", "-q", h.r.t.host+":"+remotePath, local)
	if out, err := exec.CommandContext(ctx, "scp", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("scp from %s: %v\n%s", h.r.t.host, err, out)
	}
	return nil
}

// close deletes the staging directory on the build host and ends the connection.
func (h *buildHost) close() {
	ctx := context.Background()
	if _, err := h.r.output(ctx, "rm -rf "+shQuote(h.stage)); err != nil {
		fmt.Fprintf(os.Stderr, "remotetest: cleaning up %s on %s: %v\n", h.stage, h.r.t.host, err)
	}
	h.r.close()
}
