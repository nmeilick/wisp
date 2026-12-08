// Package servenet serves a standalone manager ([service.Service]) on the network: it opens netserve listeners whose
// requests the manager's tokens and roles decide (package access), with the web dashboard on the same origin, and it
// opens the loopback listener of the browser login on demand, so POST /v1/daemon/login on the local socket hands out
// login codes (the CLI's 'web' command).
package servenet

import (
	"context"
	"log/slog"
	"sync"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/netserve"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/webui"
)

// LoopbackAddr is where the browser login's listener opens: a free port on the IPv4 loopback address, without TLS.
const LoopbackAddr = "127.0.0.1:0"

// Network is the network side of one manager. Create it with [New]; it serves until its context ends.
type Network struct {
	svc      *service.Service
	log      *slog.Logger
	stateDir string
	ctx      context.Context
	wg       sync.WaitGroup

	mu  sync.Mutex
	web *netserve.Server
}

// New prepares the network side of svc and makes svc issue browser logins through it. Listeners it opens serve
// until ctx ends; Wait waits for them. stateDir keeps generated certificates; empty uses the realm's state directory.
func New(ctx context.Context, svc *service.Service, stateDir string, log *slog.Logger) *Network {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if stateDir == "" && svc.Realm() != nil {
		stateDir = svc.Realm().Dirs().StateDir
	}
	n := &Network{svc: svc, log: log, stateDir: stateDir, ctx: ctx}
	svc.SetLoginIssuer(n.login)
	return n
}

// Config completes a listener's configuration: the service, the principal hook and token check of the manager's
// token store, the web dashboard, the state directory, and the logger. Fields already set are kept.
func (n *Network) Config(cfg netserve.Config) netserve.Config {
	st := n.svc.TokenStore()
	cfg.Service = n.svc
	if cfg.Principal == nil {
		cfg.Principal = netserve.AccessPrincipal(st)
	}
	if cfg.TokenCheck == nil {
		cfg.TokenCheck = netserve.AccessTokenCheck(st)
	}
	if cfg.UI == nil {
		// The network server checks the Host header before the UI sees a request.
		cfg.UI = webui.Handler(webui.Options{AllowedHosts: []string{"*"}})
	}
	if cfg.StateDir == "" {
		cfg.StateDir = n.stateDir
	}
	if cfg.Logger == nil {
		cfg.Logger = n.log
	}
	return cfg
}

// Listen opens a network listener with cfg (completed by Config) and serves it in the background.
func (n *Network) Listen(cfg netserve.Config) (*netserve.Server, error) {
	srv, err := netserve.Listen(n.ctx, n.Config(cfg))
	if err != nil {
		return nil, err
	}
	n.wg.Go(func() {
		if err := srv.Serve(n.ctx); err != nil && n.ctx.Err() == nil {
			n.log.Error("a network listener failed", "addr", srv.Addr(), "err", err)
		}
	})
	attrs := []any{"url", srv.URL()}
	if pin := srv.Pin(); pin != "" {
		attrs = append(attrs, "pin", pin)
	}
	n.log.Info("serving on the network", attrs...)
	return srv, nil
}

// login issues a browser login code of the loopback listener, which it opens on first use.
func (n *Network) login(ctx context.Context) (api.LoginCode, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ctx.Err() != nil {
		return api.LoginCode{}, api.Errorf(api.CodeStopping, "the server is shutting down")
	}
	if n.web == nil {
		srv, err := n.Listen(netserve.Config{Addr: LoopbackAddr, TLS: netserve.TLSAuto})
		if err != nil {
			return api.LoginCode{}, api.Errorf(api.CodeInternal, "opening the web listener failed: %v", err)
		}
		n.web = srv
	}
	return n.web.LoginCode(ctx)
}

// Wait waits until every listener has stopped, after the context given to New ended.
func (n *Network) Wait() { n.wg.Wait() }
