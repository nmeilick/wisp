package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// sessionPrefixes are the two path forms of a session (docs/api.md section 1.3).
var sessionPrefixes = []string{"/v1/sessions/{ref}", "/v1/groups/{group}/members/{member}"}

// sessionRef returns the session reference of a request on either path form.
func sessionRef(r *http.Request) string {
	if g := r.PathValue("group"); g != "" {
		return api.MemberName(g, r.PathValue("member"))
	}
	return r.PathValue("ref")
}

// session registers a route on a session under both path forms; the session is resolved once per request.
func (h *Handler) session(method, suffix string, fn func(c *call, s wisp.Session) error) {
	for _, prefix := range sessionPrefixes {
		h.handle(method+" "+prefix+suffix, func(c *call) error {
			id, err := c.svc.Resolve(c.ctx, sessionRef(c.r))
			if err != nil {
				return err
			}
			return fn(c, c.svc.Session(id))
		})
	}
}

func unsupported(what string) error {
	return api.Errorf(api.CodeUnsupported, "this server does not offer %s", what)
}

func (h *Handler) routes() {
	h.mux.HandleFunc("GET /v1", h.discover)
	h.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		h.fail(w, r, api.Errorf(api.CodeNoRoute, "no resource %s %s", r.Method, r.URL.Path))
	})

	h.handle("GET /v1/daemon", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		info, err := c.svc.Daemon(c.ctx)
		if err != nil {
			return err
		}
		return c.json(http.StatusOK, info)
	})
	h.handle("POST /v1/daemon/shutdown", func(c *call) error {
		var req api.ShutdownRequest
		if err := c.body(&req, false); err != nil {
			return err
		}
		sd, ok := c.svc.(wisp.Shutdowner)
		if !ok {
			return unsupported("shutdown")
		}
		if err := sd.Shutdown(c.ctx, req); err != nil {
			return err
		}
		return c.noContent()
	})

	h.handle("POST /v1/daemon/upgrade", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		u, ok := c.svc.(wisp.SessionUpgrader)
		if !ok {
			return unsupported("session upgrades")
		}
		out, err := u.UpgradeSessions(c.ctx)
		if err != nil {
			return err
		}
		return c.json(http.StatusOK, api.SessionUpgrades{Upgrades: out})
	})

	h.handle("GET /v1/daemon/tokens", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		dk, ok := c.svc.(wisp.DaemonTokenKeeper)
		if !ok {
			return unsupported("daemon tokens")
		}
		tokens, err := dk.DaemonTokens(c.ctx)
		return answer(c, http.StatusOK)(api.TokenList{Tokens: tokens}, err)
	})
	h.handle("POST /v1/daemon/tokens", func(c *call) error {
		var t api.TokenSpec
		if err := c.body(&t, false); err != nil {
			return err
		}
		dk, ok := c.svc.(wisp.DaemonTokenKeeper)
		if !ok {
			return unsupported("daemon tokens")
		}
		return answer(c, http.StatusCreated)(dk.AddDaemonToken(c.ctx, t))
	})
	h.handle("DELETE /v1/daemon/tokens/{label}", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		dk, ok := c.svc.(wisp.DaemonTokenKeeper)
		if !ok {
			return unsupported("daemon tokens")
		}
		return done(c, dk.DeleteDaemonToken(c.ctx, c.r.PathValue("label")))
	})
	h.handle("POST /v1/daemon/login", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		li, ok := c.svc.(wisp.LoginIssuer)
		if !ok {
			return unsupported("browser logins")
		}
		code, err := li.IssueLogin(c.ctx)
		if err != nil {
			return err
		}
		return c.json(http.StatusOK, code)
	})

	h.handle("GET /v1/sessions", func(c *call) error {
		var f api.Filter
		if err := c.query(&f); err != nil {
			return err
		}
		list, err := c.svc.List(c.ctx, f)
		if err != nil {
			return err
		}
		return c.json(http.StatusOK, api.SessionList{Sessions: list})
	})
	h.handle("POST /v1/sessions", h.start)

	h.session("GET", "", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Status(c.ctx))
	})
	h.session("PATCH", "", func(c *call, s wisp.Session) error {
		var p api.SessionPatch
		if err := c.body(&p, true); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Patch(c.ctx, p))
	})
	h.session("DELETE", "", func(c *call, s wisp.Session) error {
		var o api.RemoveOptions
		if err := c.query(&o); err != nil {
			return err
		}
		return done(c, s.Remove(c.ctx, o))
	})
	h.session("POST", "/input", func(c *call, s wisp.Session) error {
		var b api.Batch
		if err := c.body(&b, false); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Input(c.ctx, b))
	})
	h.session("POST", "/wait", func(c *call, s wisp.Session) error {
		var u api.Until
		if err := c.body(&u, false); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Wait(c.ctx, u))
	})
	h.session("POST", "/resize", func(c *call, s wisp.Session) error {
		var sz api.Resize
		if err := c.body(&sz, false); err != nil {
			return err
		}
		return done(c, s.Resize(c.ctx, sz.Cols, sz.Rows))
	})
	h.session("POST", "/stop", func(c *call, s wisp.Session) error {
		var o api.StopOptions
		if err := c.body(&o, false); err != nil {
			return err
		}
		return done(c, s.Stop(c.ctx, o))
	})
	h.session("POST", "/respawn", func(c *call, s wisp.Session) error {
		var o api.RespawnOptions
		if err := c.body(&o, false); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Respawn(c.ctx, o))
	})
	h.session("POST", "/ack", func(c *call, s wisp.Session) error {
		var a api.Ack
		if err := c.body(&a, false); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Ack(c.ctx, a))
	})
	h.session("GET", "/screen", func(c *call, s wisp.Session) error {
		var v api.ViewSpec
		if err := c.query(&v); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Screen(c.ctx, v))
	})
	h.session("GET", "/commands", func(c *call, s wisp.Session) error {
		var q api.CommandsQuery
		if err := c.query(&q); err != nil {
			return err
		}
		cmds, err := s.Commands(c.ctx, q)
		return answer(c, http.StatusOK)(api.CommandList{Commands: cmds}, err)
	})
	h.session("GET", "/alerts", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		alerts, err := s.Alerts(c.ctx)
		return answer(c, http.StatusOK)(api.AlertList{Alerts: alerts}, err)
	})
	h.session("PUT", "/alerts/{name}", func(c *call, s wisp.Session) error {
		var a api.Alert
		if err := c.body(&a, false); err != nil {
			return err
		}
		name := c.r.PathValue("name")
		if a.Name == "" {
			a.Name = name
		} else if a.Name != name {
			return api.Invalid("name", "the body names alert %q, the path %q", a.Name, name)
		}
		return done(c, s.PutAlert(c.ctx, a))
	})
	h.session("DELETE", "/alerts/{name}", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return done(c, s.DeleteAlert(c.ctx, c.r.PathValue("name")))
	})
	h.session("GET", "/recording", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Recording(c.ctx))
	})
	h.session("PUT", "/recording", func(c *call, s wisp.Session) error {
		var spec api.RecordingSpec
		if err := c.body(&spec, false); err != nil {
			return err
		}
		return answer(c, http.StatusCreated)(s.StartRecording(c.ctx, spec))
	})
	h.session("POST", "/recording/mark", func(c *call, s wisp.Session) error {
		var m api.MarkRequest
		if err := c.body(&m, false); err != nil {
			return err
		}
		return done(c, s.MarkRecording(c.ctx, m))
	})
	h.session("POST", "/recording/rotate", func(c *call, s wisp.Session) error {
		var empty struct{}
		if err := c.body(&empty, false); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.RotateRecording(c.ctx))
	})
	h.session("DELETE", "/recording", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.StopRecording(c.ctx))
	})
	h.session("GET", "/clients", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		clients, err := s.Clients(c.ctx)
		return answer(c, http.StatusOK)(api.ClientList{Clients: clients}, err)
	})
	h.session("DELETE", "/clients/{id}", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return done(c, s.Detach(c.ctx, api.ID(c.r.PathValue("id"))))
	})
	h.session("GET", "/tokens", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		tk, ok := s.(wisp.TokenKeeper)
		if !ok {
			return unsupported("tokens")
		}
		tokens, err := tk.Tokens(c.ctx)
		return answer(c, http.StatusOK)(api.TokenList{Tokens: tokens}, err)
	})
	h.session("POST", "/tokens", func(c *call, s wisp.Session) error {
		var t api.TokenSpec
		if err := c.body(&t, false); err != nil {
			return err
		}
		tk, ok := s.(wisp.TokenKeeper)
		if !ok {
			return unsupported("tokens")
		}
		return answer(c, http.StatusCreated)(tk.AddToken(c.ctx, t))
	})
	h.session("DELETE", "/tokens/{label}", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		tk, ok := s.(wisp.TokenKeeper)
		if !ok {
			return unsupported("tokens")
		}
		return done(c, tk.DeleteToken(c.ctx, c.r.PathValue("label")))
	})
	h.session("PUT", "/lock", func(c *call, s wisp.Session) error {
		var spec api.LockSpec
		if err := c.body(&spec, false); err != nil {
			return err
		}
		l, ok := s.(wisp.Locker)
		if !ok {
			return unsupported("locking sessions")
		}
		return answer(c, http.StatusOK)(l.Lock(c.ctx, spec))
	})
	h.session("DELETE", "/lock", func(c *call, s wisp.Session) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		l, ok := s.(wisp.Locker)
		if !ok {
			return unsupported("locking sessions")
		}
		return answer(c, http.StatusOK)(l.Unlock(c.ctx))
	})

	h.handle("GET /v1/groups", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		groups, err := c.svc.Groups(c.ctx)
		return answer(c, http.StatusOK)(api.GroupList{Groups: groups}, err)
	})
	h.handle("GET /v1/groups/{g}", func(c *call) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(c.svc.Group(c.ctx, c.r.PathValue("g")))
	})
	h.handle("PUT /v1/groups/{g}", func(c *call) error {
		var spec api.GroupSpec
		if err := c.body(&spec, false); err != nil {
			return err
		}
		name := c.r.PathValue("g")
		if cr, ok := c.svc.(wisp.Creator); ok {
			g, created, err := cr.PutGroupCreated(c.ctx, name, spec)
			return answer(c, createdStatus(created))(g, err)
		}
		status := http.StatusOK
		if _, err := c.svc.Group(c.ctx, name); errors.Is(err, api.CodeNoGroup) {
			status = http.StatusCreated
		}
		return answer(c, status)(c.svc.PutGroup(c.ctx, name, spec))
	})
	h.handle("PATCH /v1/groups/{g}/policy", func(c *call) error {
		var p api.GroupPolicy
		if err := c.body(&p, false); err != nil {
			return err
		}
		pr, ok := c.svc.(wisp.PolicyReducer)
		if !ok {
			return unsupported("lowering a group's policy")
		}
		return answer(c, http.StatusOK)(pr.ReduceGroup(c.ctx, c.r.PathValue("g"), p))
	})
	h.handle("DELETE /v1/groups/{g}", func(c *call) error {
		var o api.RemoveOptions
		if err := c.query(&o); err != nil {
			return err
		}
		return done(c, c.svc.DeleteGroup(c.ctx, c.r.PathValue("g"), o))
	})

	h.self("GET /v1/self", func(c *call, s wisp.Selfer) error {
		if err := c.noQuery(); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.Self(c.ctx))
	})
	h.self("PATCH /v1/self", func(c *call, s wisp.Selfer) error {
		var p api.SelfPatch
		if err := c.body(&p, true); err != nil {
			return err
		}
		return answer(c, http.StatusOK)(s.PatchSelf(c.ctx, p))
	})

	h.streamRoutes()
}

// answer returns a function that answers with the value, or fails with err.
func answer(c *call, status int) func(v any, err error) error {
	return func(v any, err error) error {
		if err != nil {
			return err
		}
		return c.json(status, v)
	}
}

// done answers 204, or fails with err.
func done(c *call, err error) error {
	if err != nil {
		return err
	}
	return c.noContent()
}

func (h *Handler) discover(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		h.fail(w, r, api.Invalid("", "discovery takes no parameters"))
		return
	}
	p, err := h.principal(r, false)
	if err != nil {
		p = api.Principal{} // discovery is served to everyone, even with a bad credential
	}
	svc := h.scope(p)
	if svc == nil {
		svc = h.svc
	}
	d, err := svc.Discover(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	d.Listener = h.o.Listener
	c := &call{h: h, w: w, r: r}
	_ = c.json(http.StatusOK, d)
}

// start answers POST /v1/sessions: 201 for a new session, 200 when if_exists keep returned a running one.
func (h *Handler) start(c *call) error {
	var spec api.Spec
	if err := c.body(&spec, false); err != nil {
		return err
	}
	if cr, ok := c.svc.(wisp.Creator); ok {
		s, created, err := cr.StartCreated(c.ctx, spec)
		if err != nil {
			return err
		}
		return answer(c, createdStatus(created))(s.Status(c.ctx))
	}
	began := time.Now()
	s, err := c.svc.Start(c.ctx, spec)
	if err != nil {
		return err
	}
	info, err := s.Status(c.ctx)
	if err != nil {
		return err
	}
	status := http.StatusCreated
	if spec.IfExists == api.IfExistsKeep && !info.Created.IsZero() && info.Created.Before(began) {
		status = http.StatusOK
	}
	return c.json(status, info)
}

func createdStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// self registers a self endpoint route (docs/embedding.md E10). It is served on the ambient local listener, and on
// host listeners only to requests the host's hook identifies as self principals.
func (h *Handler) self(pattern string, fn func(c *call, s wisp.Selfer) error) {
	h.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if h.o.Listener == api.ListenerToken {
			h.fail(w, r, api.Errorf(api.CodeNoRoute, "the self endpoint is served on local listeners only"))
			return
		}
		c, release, err := h.begin(w, r, true, &h.requests)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		defer release()
		if c.p.Kind != api.PrincipalSelf {
			h.fail(w, r, api.Errorf(api.CodeNoRoute, "the self endpoint is served to self credentials only"))
			return
		}
		s, ok := c.svc.(wisp.Selfer)
		if !ok {
			h.fail(w, r, unsupported("the self endpoint"))
			return
		}
		if err := fn(c, s); err != nil {
			h.fail(w, r, err)
		}
	})
}
