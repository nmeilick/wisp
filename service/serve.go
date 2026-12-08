package service

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/httpapi/local"
)

// listen opens the realm's endpoints (Config.Serve and Config.TokenEndpoint) and prepares the servers that Run
// serves on them.
func (s *Service) listen() error {
	if s.cfg.Serve {
		l, err := listenLocal(s.realm.Dirs().Endpoint(), s.log)
		if err != nil {
			return fmt.Errorf("listening on the realm's endpoint: %w", err)
		}
		s.handler = httpapi.New(s, httpapi.Options{Listener: api.ListenerAmbient, Limits: s.limits, Logger: s.log})
		s.listener = l
		s.server = httpapi.NewServer(s.handler, s.log)
	}
	if s.cfg.TokenEndpoint {
		l, err := listenLocal(s.realm.Dirs().TokenEndpoint(), s.log)
		if err != nil {
			if s.listener != nil {
				_ = s.listener.Close()
			}
			return fmt.Errorf("listening on the realm's token endpoint: %w", err)
		}
		h := httpapi.New(s, httpapi.Options{Listener: api.ListenerToken, Limits: s.limits, Logger: s.log,
			KnownToken: s.knownToken})
		s.tok = &served{listener: l, handler: h, server: httpapi.NewServer(h, s.log)}
	}
	return nil
}

// served is one more listener the manager serves.
type served struct {
	listener net.Listener
	handler  *httpapi.Handler
	server   *http.Server
}

func listenLocal(ep Endpoint, log *slog.Logger) (net.Listener, error) {
	o := local.ListenOptions{RemoveStale: true, Logger: log}
	if ep.Pipe != "" {
		return local.ListenPipe(ep.Pipe, o)
	}
	return local.ListenUnix(ep.Unix, o)
}

// stopServing ends the endpoints' streams and requests.
func (s *Service) stopServing() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.server != nil {
		_ = s.handler.Shutdown(ctx)
		_ = s.server.Shutdown(ctx)
		_ = s.listener.Close()
	}
	if s.tok != nil {
		_ = s.tok.handler.Shutdown(ctx)
		_ = s.tok.server.Shutdown(ctx)
		_ = s.tok.listener.Close()
	}
}

// TokenEndpoint returns the address of the realm's token-only endpoint (Config.TokenEndpoint): a unix socket next to
// the manager's, or on Windows a named pipe. Hand it to sandboxed programs, never the runtime directory itself.
func (d RealmDirs) TokenEndpoint() Endpoint {
	if runtime.GOOS == "windows" {
		return Endpoint{Pipe: pipeName(d.Dir, "token")}
	}
	return Endpoint{Unix: filepath.Join(d.RuntimeDir, "token.sock")}
}
