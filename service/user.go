package service

import (
	"os"

	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/internal/endpoint"
	roles "github.com/nmeilick/wisp/internal/entry"
)

// UserTarget returns the client target of the user's own wisp service, the server the wisp command talks to, so that
// a host program can reach the sessions the user runs with the wisp command. It reads the wisp command's plain
// variables whatever prefix the host uses: WISP_SOCKET, a socket (a named pipe on Windows); else WISP_REMOTE, a name
// from the user's remotes list or a URL, resolved through that list with its pin and token; else the endpoint of the
// realm DefaultRealmDirs("wisp"). The tokens of WISP_TOKEN and WISP_TOKENS follow any token of the remotes list.
//
// UserTarget only resolves; it neither dials nor starts a manager. The tokens the wisp command keeps for sessions it
// locked are not added. The caller sets the target's Logger, TLS, and AllowLowerServer as it needs and passes it to
// client.Dial.
func UserTarget() (client.Target, error) {
	env := func(name string) string { return os.Getenv(roles.DefaultPrefix + name) }
	var t client.Target
	if socket, ref := endpoint.FromEnv(env); socket != "" || ref != "" {
		var err error
		if t, err = endpoint.Target(socket, ref, os.Getenv); err != nil {
			return client.Target{}, err
		}
	} else {
		dirs, err := DefaultRealmDirs("wisp")
		if err != nil {
			return client.Target{}, err
		}
		ep := dirs.Endpoint()
		t = client.Target{Unix: ep.Unix, Pipe: ep.Pipe}
	}
	t.Tokens = append(t.Tokens, endpoint.Tokens(env)...)
	return t, nil
}
