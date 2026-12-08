package servenet_test

import (
	"bytes"
	"context"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/cli"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/servenet"
	"github.com/nmeilick/wisp/service"
)

// TestWebLoginOverLoopback runs 'web --no-open' against a manager, posts the code of the page it wrote as a browser
// would, and uses the login the answer carries against the loopback listener.
func TestWebLoginOverLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = svc.Run(ctx) }()
	defer svc.Close()
	nctx, stop := context.WithCancel(ctx)
	nw := servenet.New(nctx, svc, t.TempDir(), nil)
	defer func() { stop(); nw.Wait() }()

	var out, errOut bytes.Buffer
	local := svc.As(api.Principal{Kind: api.PrincipalLocal, ID: "test"})
	code := cli.Main(ctx, cli.Config{
		Connect: func(context.Context, cli.Target) (wisp.Service, error) { return local, nil },
		Stdout:  &out, Stderr: &errOut, LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"web", "--no-open"})
	if code != 0 {
		t.Fatalf("web exited %d: %s", code, errOut.String())
	}
	page, err := os.ReadFile(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	form := regexp.MustCompile(`action="([^"]+)".*value="([^"]+)"`).FindSubmatch(page)
	if form == nil {
		t.Fatalf("no login form in %s", page)
	}
	action, loginCode := html.UnescapeString(string(form[1])), html.UnescapeString(string(form[2]))
	if !strings.HasPrefix(action, "http://127.0.0.1:") {
		t.Fatalf("the login posts to %s, not the loopback listener", action)
	}
	base := strings.TrimSuffix(action, "/v1/login")

	// Without the login, the listener serves nothing.
	keyless, err := client.Dial(ctx, client.Target{URL: base})
	if err == nil {
		_, err = keyless.Start(ctx, api.Spec{Transport: api.TransportBridge})
		keyless.Close()
	}
	if !strings.Contains(strings.ToLower(errText(err)), "unauthorized") {
		t.Fatalf("a keyless client on the web listener: %v", err)
	}

	res, err := http.PostForm(action, url.Values{"code": {loginCode}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := regexp.MustCompile(`name="wisp-login" content="([^"]+)"`).FindSubmatch(body)
	if res.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("login answered %d: %s", res.StatusCode, body)
	}
	cred := html.UnescapeString(string(m[1]))

	// The login has the daemon token's authority: it starts programs and sees open sessions.
	c, err := client.Dial(ctx, client.Target{URL: base, Tokens: []string{cred}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := c.Start(ctx, api.Spec{Name: "from-browser", Transport: api.TransportBridge})
	if err != nil {
		t.Fatalf("starting a session with the browser login: %v", err)
	}
	if list, err := c.List(ctx, api.Filter{}); err != nil || len(list) != 1 || list[0].ID != s.ID() {
		t.Fatalf("list with the browser login: %+v, %v", list, err)
	}
	// The code was single-use.
	res, err = http.PostForm(action, url.Values{"code": {loginCode}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a second login with the same code answered %d", res.StatusCode)
	}
}

func TestRemoteCommands(t *testing.T) {
	path := t.TempDir() + "/remotes.toml"
	run := func(args ...string) string {
		var out, errOut bytes.Buffer
		code := cli.Main(context.Background(), cli.Config{RemotesPath: path, Stdout: &out, Stderr: &errOut,
			Stdin: strings.NewReader(""), LookupEnv: func(string) (string, bool) { return "", false }}, args)
		if code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, errOut.String())
		}
		return out.String()
	}
	run("remote", "add", "lab", "http://127.0.0.1:8080", "--token-env", "LAB_TOKEN")
	if out := run("remote", "list"); !strings.Contains(out, "lab") || !strings.Contains(out, "env LAB_TOKEN") {
		t.Fatalf("list after add:\n%s", out)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "token_env") {
		t.Fatalf("the remotes file: %s, %v", data, err)
	}
	run("remote", "remove", "lab")
	if out := run("remote", "list"); strings.Contains(out, "lab") {
		t.Fatalf("list after remove:\n%s", out)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
