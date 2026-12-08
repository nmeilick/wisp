// Package webui serves the browser dashboard: a live preview of every running session, and a window per session with
// a full terminal that can take the writer role.
//
// The pages are built from frontend/ (TypeScript, Vite, xterm.js) into dist/, which is committed and embedded, so
// building a program with this package needs no Node. The pages call the wire API at relative paths (/v1/...), so
// [Handler] belongs on the same origin as an httpapi handler; [Mount] puts both on one mux. Every check that protects
// sessions (Host and Origin headers, tokens) stays in the API handler; this package only serves static files, with
// strict security headers:
//
//   - a Content-Security-Policy without 'unsafe-inline' or 'unsafe-eval': scripts, styles, fonts, and connections only
//     from the page's own origin, plus a fresh nonce per page load for the <style> elements xterm.js creates;
//     frame-ancestors 'none', base-uri 'none', form-action 'none';
//   - Referrer-Policy no-referrer, X-Content-Type-Options nosniff, X-Frame-Options DENY, and same-origin opener and
//     resource policies.
//
// Browsers authenticate as the wire API describes: REST requests carry a bearer token and streams carry it in the
// Sec-WebSocket-Protocol header. The dashboard asks for a token when the API answers 401 and keeps it only in the
// tab's session storage.
package webui

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"io/fs"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// dist holds the built frontend; `make web` rebuilds it.
//
//go:embed all:dist
var dist embed.FS

// noncePlaceholder is the value of html.cspNonce in frontend/vite.config.ts: the build writes it into every nonce
// attribute, and the handler replaces it with a fresh nonce per page load.
const noncePlaceholder = "WEBUI_CSP_NONCE"

// Options configure [Handler].
type Options struct {
	// AllowedHosts lists the Host header values (without port; "*" allows any) the handler serves, a defense against
	// DNS rebinding. Nil allows localhost, 127.0.0.1, and ::1, as httpapi.Options.AllowedHosts does on ambient and
	// token listeners. Pass the hosts the API handler serves: on a host listener, whose API handler allows any host by
	// default, that is []string{"*"} unless the host restricts it.
	AllowedHosts []string
}

// file is one embedded file, ready to serve.
type file struct {
	data        []byte
	contentType string
	// parts is the page split at the nonce placeholder; set for HTML pages, which get a nonce per request.
	parts [][]byte
	cache string
}

type handler struct {
	files map[string]*file
	hosts []string
}

// Handler returns a handler that serves the dashboard at "/", the session window at "/window.html", and their assets
// under "/assets/". It answers only GET and HEAD; other paths are not found.
func Handler(o Options) http.Handler {
	h := &handler{files: map[string]*file{}, hosts: o.AllowedHosts}
	if h.hosts == nil {
		h.hosts = []string{"localhost", "127.0.0.1", "::1"}
	}
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		return h // unreachable: dist is embedded at build time
	}
	_ = fs.WalkDir(sub, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(sub, name)
		if err != nil {
			return err
		}
		f := &file{data: data, contentType: contentType(name), cache: "no-cache"}
		switch {
		case strings.HasSuffix(name, ".html"):
			f.parts = bytes.Split(data, []byte(noncePlaceholder))
			f.cache = "no-store"
		case strings.HasPrefix(name, "assets/"):
			f.cache = "public, max-age=31536000, immutable" // file names carry a content hash
		}
		h.files["/"+name] = f
		return nil
	})
	if f, ok := h.files["/index.html"]; ok {
		h.files["/"] = f
	}
	return h
}

// Mount registers api for the wire API ("/v1" and everything below it) and the dashboard for every other path on
// mux, so the pages and the API share one origin. It panics, as http.ServeMux does, when mux already has a
// conflicting pattern.
func Mount(mux *http.ServeMux, api http.Handler, o Options) {
	mux.Handle("/v1", api)
	mux.Handle("/v1/", api)
	mux.Handle("/", Handler(o))
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hdr := w.Header()
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("X-Frame-Options", "DENY")
	hdr.Set("Cross-Origin-Opener-Policy", "same-origin")
	hdr.Set("Cross-Origin-Resource-Policy", "same-origin")
	hdr.Set("Content-Security-Policy", csp(""))
	if !h.hostAllowed(r.Host) {
		http.Error(w, "this host is not served here", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hdr.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	f, ok := h.files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	body := f.data
	if f.parts != nil {
		nonce, err := newNonce()
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		body = bytes.Join(f.parts, []byte(nonce))
		hdr.Set("Content-Security-Policy", csp(nonce))
	}
	hdr.Set("Content-Type", f.contentType)
	hdr.Set("Cache-Control", f.cache)
	hdr.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// csp returns the Content-Security-Policy of a response; nonce, when set, allows the page's own <style> elements.
func csp(nonce string) string {
	style := "style-src 'self'"
	if nonce != "" {
		style += " 'nonce-" + nonce + "'"
	}
	return "default-src 'none'; script-src 'self'; " + style + "; font-src 'self'; img-src 'self'; " +
		"connect-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

func newNonce() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (h *handler) hostAllowed(host string) bool {
	name := host
	if hn, _, err := net.SplitHostPort(host); err == nil {
		name = hn
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	for _, a := range h.hosts {
		if a == "*" || strings.EqualFold(a, name) {
			return true
		}
	}
	return false
}

// contentType maps the extensions the build produces to media types without consulting the system's MIME tables,
// which differ between machines.
func contentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".woff2":
		return "font/woff2"
	case ".json":
		return "application/json"
	case ".png":
		return "image/png"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}
