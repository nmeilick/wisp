package netserve

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi"
)

// Defaults of the browser login.
const (
	DefaultLoginCodeTTL = time.Minute
	DefaultLoginTTL     = 12 * time.Hour
	maxLoginCodes       = 16
	maxLogins           = 256
)

// Paths of the login endpoints, outside the API's resources.
const (
	LoginPath  = "/v1/login"
	LogoutPath = "/v1/logout"
)

// LoginPrefix starts every login credential, which tells it apart from the tokens a request presents next to it.
const LoginPrefix = "wlg_"

// LoginStorageKey is the session storage key under which the login page leaves the credential for the web UI.
const LoginStorageKey = "wisp-web-token"

type login struct {
	label   string // names the login in logs and principals; not a secret
	expires time.Time
}

// logins holds the single-use login codes and the browser logins of one listener, in memory only: they end with
// the listener, so a page another program later serves on the same port finds only dead logins.
type logins struct {
	now     func() time.Time
	codeTTL time.Duration
	ttl     time.Duration

	mu       sync.Mutex
	codes    map[[sha256.Size]byte]time.Time // code hash to expiry
	sessions map[[sha256.Size]byte]login     // credential hash to login
}

func randomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("netserve: reading randomness: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// issue returns a fresh single-use login code.
func (l *logins) issue() (string, time.Time, error) {
	code, err := randomSecret()
	if err != nil {
		return "", time.Time{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.codes == nil {
		l.codes = map[[sha256.Size]byte]time.Time{}
	}
	for k, exp := range l.codes {
		if !now.Before(exp) || len(l.codes) >= maxLoginCodes {
			delete(l.codes, k)
		}
	}
	exp := now.Add(l.codeTTL)
	l.codes[sha256.Sum256([]byte(code))] = exp
	return code, exp, nil
}

// redeem uses up a code and starts a login, returning its credential. It fails for an unknown, used, or expired
// code.
func (l *logins) redeem(code string) (cred string, lg login, ok bool, err error) {
	key := sha256.Sum256([]byte(code))
	l.mu.Lock()
	exp, found := l.codes[key]
	delete(l.codes, key)
	now := l.now()
	l.mu.Unlock()
	if !found || !now.Before(exp) {
		return "", login{}, false, nil
	}
	secret, err := randomSecret()
	if err != nil {
		return "", login{}, false, err
	}
	cred = LoginPrefix + secret
	sum := sha256.Sum256([]byte(cred))
	lg = login{label: hex.EncodeToString(sum[:4]), expires: now.Add(l.ttl)}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions == nil {
		l.sessions = map[[sha256.Size]byte]login{}
	}
	if len(l.sessions) >= maxLogins {
		l.pruneLocked(now)
	}
	l.sessions[sum] = lg
	return cred, lg, true, nil
}

// check returns the login of a credential.
func (l *logins) check(cred string) (login, bool) {
	sum := sha256.Sum256([]byte(cred))
	l.mu.Lock()
	defer l.mu.Unlock()
	lg, ok := l.sessions[sum]
	if ok && !l.now().Before(lg.expires) {
		delete(l.sessions, sum)
		return login{}, false
	}
	return lg, ok
}

// end removes the login of a credential.
func (l *logins) end(cred string) {
	sum := sha256.Sum256([]byte(cred))
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.sessions, sum)
}

// pruneLocked drops expired logins, and the one that expires first when the table stays full.
func (l *logins) pruneLocked(now time.Time) {
	var first [sha256.Size]byte
	var at time.Time
	for k, lg := range l.sessions {
		if !now.Before(lg.expires) {
			delete(l.sessions, k)
			continue
		}
		if at.IsZero() || lg.expires.Before(at) {
			first, at = k, lg.expires
		}
	}
	if len(l.sessions) >= maxLogins {
		delete(l.sessions, first)
	}
}

// takeLogins splits the login credentials off a request's tokens. It returns the other tokens, the label of the
// first current login, and whether a login credential named no current login (one from before a restart, say).
func (l *logins) takeLogins(tokens []string) (rest []string, label string, stale bool) {
	for _, t := range tokens {
		if !strings.HasPrefix(t, LoginPrefix) {
			rest = append(rest, t)
			continue
		}
		if lg, ok := l.check(t); ok {
			if label == "" {
				label = lg.label
			}
		} else {
			stale = true
		}
	}
	return rest, label, stale
}

// loginPage is the page a browser opens to log in: it posts the code to the listener at once, so the code never
// appears in a URL, the browser's history, or a command line.
const loginPage = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="referrer" content="no-referrer"><title>wisp login</title></head>
<body><form method="post" action="{{.Action}}"><input type="hidden" name="code" value="{{.Code}}">
<noscript><button type="submit">Log in to wisp</button></noscript></form>
<script>document.forms[0].submit()</script></body></html>
`

// loggedInPage answers a successful login on the listener's own origin. Its script leaves the credential in the
// tab's session storage, which browsers keep per tab and per scheme, host, and port, and replaces the page with the
// web UI, which sends the credential as a header. Nothing is stored that the browser would send on its own, so a
// server of another user on another port of the host never receives it.
const loggedInPage = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="referrer" content="no-referrer"><title>wisp</title>
<meta name="wisp-login" content="{{.Cred}}"></head>
<body><noscript>Logging in to wisp needs JavaScript.</noscript>
<script>{{.Script}}</script></body></html>
`

// loggedInScript is the only script of loggedInPage; the page's Content-Security-Policy allows it by its hash.
const loggedInScript = `try{sessionStorage.setItem("` + LoginStorageKey + `",document.querySelector("meta[name=wisp-login]").content)}catch(e){}location.replace("/")`

func writeLoginFile(dir, action, code string) (string, error) {
	t, err := template.New("login").Parse(loginPage)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, struct{ Action, Code string }{action, code}); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "wisp-login-*.html")
	if err != nil {
		return "", fmt.Errorf("netserve: writing the login page: %w", err)
	}
	// CreateTemp already makes the file 0600 on Unix.
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", fmt.Errorf("netserve: writing the login page: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("netserve: writing the login page: %w", err)
	}
	return filepath.Clean(f.Name()), nil
}

// serveLogin answers POST /v1/login: it exchanges a code from the form field "code" for a login credential, which
// the answer's page leaves in the tab's session storage. No cookie is set.
func (s *Server) serveLogin(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	// The login page is a local file, whose requests carry Origin "null"; a code is single-use and only the
	// server's own user can get one, so the origin of a login does not matter beyond that.
	if o := r.Header.Get("Origin"); o != "" && o != "null" && !s.originAllowed(r) {
		http.Error(w, "the origin is not allowed", http.StatusForbidden)
		return
	}
	// Codes carry 256 random bits, so failed logins need no backoff, which a hostile page could otherwise use to
	// slow down every client behind the same address.
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	cred, lg, ok, err := s.logins.redeem(r.PostForm.Get("code"))
	if err != nil {
		s.log.Error("starting a login failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !ok {
		s.log.Info("refused a login with an unknown, used, or expired code", "addr", r.RemoteAddr)
		http.Error(w, "this login link is used up or expired; run the login command again", http.StatusUnauthorized)
		return
	}
	page, err := renderLoggedIn(cred)
	if err != nil {
		s.log.Error("rendering the login answer failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.log.Info("a browser logged in", "login", lg.label, "addr", r.RemoteAddr)
	sum := sha256.Sum256([]byte(loggedInScript))
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+
		"'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(page)
}

func renderLoggedIn(cred string) ([]byte, error) {
	t, err := template.New("loggedIn").Parse(loggedInPage)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	// The script is a constant; template.JS keeps html/template from escaping it, so its hash stays the same.
	if err := t.Execute(&b, struct {
		Cred   string
		Script template.JS
	}{cred, template.JS(loggedInScript)}); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// serveLogout answers POST /v1/logout: it ends the logins whose credentials the request presents as tokens.
func (s *Server) serveLogout(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	if !s.originAllowed(r) {
		http.Error(w, "the origin is not allowed", http.StatusForbidden)
		return
	}
	tokens, _ := httpapi.RequestTokens(r)
	for _, t := range tokens {
		if strings.HasPrefix(t, LoginPrefix) {
			s.logins.end(t)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func noStore(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

// tooMany refuses a client that has to wait d before it presents credentials again: a 429 limit with Retry-After,
// with the API's error body on API paths.
func (s *Server) tooMany(w http.ResponseWriter, r *http.Request, d time.Duration) {
	d = max(d, time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(int((d+time.Second-1)/time.Second)))
	s.refuse(w, r, api.Errorf(api.CodeLimit, "too many failed attempts; try again later"))
}
