package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/internal/endpoint"
	"github.com/nmeilick/wisp/netserve"
	"github.com/nmeilick/wisp/remote"
)

// webCommand logs the user's browser in to the server's loopback web listener.
func (a *app) webCommand() *cobra.Command {
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "web [--no-open]",
		Short: "open the web dashboard in the browser, logged in",
		Long: `Asks the server for a single-use login code of its loopback web listener (opened on 127.0.0.1 on first
use), writes a page that posts the code into a private file, and opens that file in the browser, which is then
logged in with the daemon token's authority. The code never appears in a URL or a command line; it is valid for a
minute and only once. The next run removes pages whose codes have expired. --no-open prints the file's path instead
of opening it.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			li, ok := svc.(wisp.LoginIssuer)
			if !ok {
				return notYet("'web'", "this server offers no browser logins")
			}
			code, err := li.IssueLogin(ctx)
			if err != nil {
				return err
			}
			sweepLoginPages(os.TempDir(), a.name+"-web-", time.Now())
			dir, err := os.MkdirTemp("", a.name+"-web-")
			if err != nil {
				return err
			}
			page, err := netserve.WriteLoginPage(dir, code)
			if err != nil {
				return err
			}
			if noOpen || a.cfg.OpenURL == nil {
				fmt.Fprintln(a.stdout, page)
				return nil
			}
			if err := a.cfg.OpenURL(page); err != nil {
				return fail("opening the browser failed (%v); open %s yourself", err, page)
			}
			fmt.Fprintf(a.stderr, "opened %s in the browser\n", strings.TrimSuffix(code.URL, netserve.LoginPath))
			return nil
		},
	}
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print the login page's path instead of opening it")
	return cmd
}

// loginPageLife is how long a login page of an earlier run stays: its code is valid for a minute.
const loginPageLife = 2 * time.Minute

// sweepLoginPages removes the private directories in tmp that earlier runs of 'web' wrote their login pages into
// (named prefix and a random suffix), once the pages are older than their codes can live. A directory that holds
// anything but one login page stays.
func sweepLoginPages(tmp, prefix string, now time.Time) {
	dirs, _ := filepath.Glob(filepath.Join(tmp, prefix+"*"))
	for _, d := range dirs {
		fi, err := os.Lstat(d)
		if err != nil || !fi.IsDir() || now.Sub(fi.ModTime()) < loginPageLife {
			continue
		}
		ents, err := os.ReadDir(d)
		if err != nil || len(ents) > 1 {
			continue
		}
		if len(ents) == 1 {
			if ok, _ := filepath.Match("wisp-login-*.html", ents[0].Name()); !ok || !ents[0].Type().IsRegular() {
				continue
			}
			if err := os.Remove(filepath.Join(d, ents[0].Name())); err != nil {
				continue
			}
		}
		_ = os.Remove(d)
	}
}

// remotes loads the store of named remote servers.
func (a *app) remotes() (*remote.Store, error) {
	path, err := a.remotesPath()
	if err != nil {
		return nil, err
	}
	return remote.Load(path)
}

// remotesPath is where the remotes list lives: beside the default config file (not one --config names); see
// endpoint.RemotesPath.
func (a *app) remotesPath() (string, error) {
	if a.cfg.RemotesPath != "" {
		return a.cfg.RemotesPath, nil
	}
	path, err := endpoint.RemotesPath(a.name, a.getenv)
	if err != nil {
		return "", fail("%v", err)
	}
	return path, nil
}

// remoteCommand manages the named remote servers that --remote reaches.
func (a *app) remoteCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "named remote servers: add, list, remove, trust",
		Long: `Remote servers are other machines' servers listening on the network (daemon run --listen). --remote NAME
(or ` + a.prefix + `REMOTE) makes every command talk to one. The list lives in ` + remote.FileName + ` beside the
default config file and holds no secrets: a remote names the file or environment variable its token comes from.
A server's key is trusted only explicitly: by a --pin from its log, by a certificate that verifies, by confirming the
key shown, or with --trust-first-use.`,
		Args: noArgs,
	}
	var pin, tokenFile, tokenEnv string
	var firstUse, yes bool
	trust := func(ctx context.Context, url string) (string, error) {
		o := remote.TrustOptions{Pin: pin, FirstUse: firstUse}
		if !yes {
			o.Confirm = a.confirmKey
		}
		return remote.Trust(ctx, url, o)
	}
	add := &cobra.Command{
		Use:   "add NAME URL [--pin PIN] [--token-file F | --token-env VAR] [--trust-first-use] [--yes]",
		Short: "add or replace a remote and trust its key",
		Args:  exactArgs(2, "NAME and URL"),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.remotes()
			if err != nil {
				return err
			}
			r := remote.Remote{URL: args[1], TokenFile: tokenFile, TokenEnv: tokenEnv}
			if err := r.Check(); err != nil {
				return usage("%v", err)
			}
			if r.Pin, err = trust(cmd.Context(), r.URL); err != nil {
				return err
			}
			if err := st.Set(args[0], r); err != nil {
				return usage("%v", err)
			}
			return st.Save()
		},
	}
	add.Flags().StringVar(&pin, "pin", "", "the server's key must have this pin (sha256:..., from its log)")
	add.Flags().StringVar(&tokenFile, "token-file", "", "present the token in file F (mode 0600)")
	add.Flags().StringVar(&tokenEnv, "token-env", "", "present the token in environment variable VAR")
	add.Flags().BoolVar(&firstUse, "trust-first-use", false, "trust whatever key the server presents now")
	add.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask; fail unless --pin, --trust-first-use, or a CA decides")
	add.MarkFlagsMutuallyExclusive("token-file", "token-env")

	var jsonOut bool
	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "list the remotes",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.remotes()
			if err != nil {
				return err
			}
			if jsonOut {
				out := map[string]remote.Remote{}
				for _, n := range st.Names() {
					out[n], _ = st.Get(n)
				}
				return a.printJSON(map[string]any{"remotes": out})
			}
			rows := [][]string{{"NAME", "URL", "PIN", "TOKEN"}}
			for _, n := range st.Names() {
				r, _ := st.Get(n)
				tok := "-"
				switch {
				case r.TokenFile != "":
					tok = "file " + r.TokenFile
				case r.TokenEnv != "":
					tok = "env " + r.TokenEnv
				}
				p := r.Pin
				if p == "" {
					p = "-"
				}
				rows = append(rows, []string{n, r.URL, p, tok})
			}
			table(a.stdout, rows)
			return nil
		},
	}
	list.Flags().BoolVarP(&jsonOut, "json", "j", false, `print {"remotes": {...}}`)

	remove := &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "forget a remote",
		Args:    exactArgs(1, "NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.remotes()
			if err != nil {
				return err
			}
			if !st.Remove(args[0]) {
				return fail("no remote named %q", args[0])
			}
			return st.Save()
		},
	}

	trustCmd := &cobra.Command{
		Use:   "trust NAME [--pin PIN] [--trust-first-use] [--yes]",
		Short: "check a remote's key again and store its new pin",
		Long:  `Trusts the key a remote's server presents now, as add does, after the server's certificate changed.`,
		Args:  exactArgs(1, "NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.remotes()
			if err != nil {
				return err
			}
			r, ok := st.Get(args[0])
			if !ok {
				return fail("no remote named %q", args[0])
			}
			if r.Pin, err = trust(cmd.Context(), r.URL); err != nil {
				return err
			}
			if err := st.Set(args[0], r); err != nil {
				return err
			}
			return st.Save()
		},
	}
	trustCmd.Flags().StringVar(&pin, "pin", "", "the server's key must have this pin (sha256:..., from its log)")
	trustCmd.Flags().BoolVar(&firstUse, "trust-first-use", false, "trust whatever key the server presents now")
	trustCmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask; fail unless --pin, --trust-first-use, or a CA decides")

	cmd.AddCommand(add, list, remove, trustCmd)
	return cmd
}

// confirmKey shows a server's key and asks whether to trust it.
func (a *app) confirmKey(p remote.Peer) (bool, error) {
	fmt.Fprintf(a.stderr, "The server's certificate is not signed by a known authority.\n  subject: %s\n", p.Subject)
	if names := slices.Concat(p.DNSNames, p.IPs); len(names) > 0 {
		fmt.Fprintf(a.stderr, "  names:   %s\n", strings.Join(names, ", "))
	}
	fmt.Fprintf(a.stderr, "  key pin: %s\nCompare the pin with the one in the server's log. Trust it? [y/N] ", p.Pin)
	line, err := bufio.NewReader(a.stdin).ReadString('\n')
	if err != nil && !errors.Is(err, os.ErrClosed) && line == "" {
		return false, nil
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}
