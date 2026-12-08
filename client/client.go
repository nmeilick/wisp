// Package client is a wisp.Service backed by a remote server: the manager on its local socket (a unix socket, or a
// named pipe on Windows), or a server on the network over HTTPS, optionally pinned to its key.
//
// [Dial] connects and returns a [Client]. Every wisp.Service and wisp.Session method maps to one request of the wire
// API (docs/api.md), and every stream to one WebSocket. Failures the server reports come back as the *api.Error it
// sent, so errors.Is(err, api.CodeNoSession) works across the wire; canceling a context cancels its request.
package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi/local"
	"github.com/nmeilick/wisp/httpapi/wire"
	"github.com/nmeilick/wisp/stream"
	"github.com/nmeilick/wisp/stream/ws"
)

// Target says where the server is. Exactly one of Unix, Pipe, and URL is set.
type Target struct {
	// Unix is the path of the server's unix socket.
	Unix string
	// Pipe is the name of the server's named pipe on Windows (see local.PipePath).
	Pipe string
	// AllowLowerServer lets an elevated client trust a pipe server that runs without elevation (see
	// local.DialOptions). Off by default.
	AllowLowerServer bool
	// URL is the base URL of a network server: https://host:port. Plain http:// is accepted only for loopback
	// addresses, for tests and for servers behind a local TLS terminator.
	URL string
	// Pin, for https URLs, is the SHA-256 of the server certificate's SubjectPublicKeyInfo, in hex, optionally
	// prefixed with "sha256:". With a pin the certificate chain is not verified against certificate authorities:
	// the key is the identity, which suits self-signed servers.
	Pin string
	// TLS is the base TLS configuration for https URLs; nil uses the system roots. TLS 1.3 is always required.
	TLS *tls.Config
	// Tokens are presented with every request and stream: the first as a bearer token, the others as Wisp-Token
	// headers.
	Tokens []string
	Logger *slog.Logger
}

// maxErrorBody bounds how much of an error answer the client reads.
const maxErrorBody = 64 << 10

// Client is a remote wisp.Service. It is safe for concurrent use; Close releases its idle connections.
type Client struct {
	t         Target
	base      string // http(s)://host without a trailing slash
	http      *http.Client
	transport *http.Transport
	log       *slog.Logger
	disc      api.Discovery
}

var (
	_ wisp.Service           = (*Client)(nil)
	_ wisp.Shutdowner        = (*Client)(nil)
	_ wisp.Selfer            = (*Client)(nil)
	_ wisp.LoginIssuer       = (*Client)(nil)
	_ wisp.DaemonTokenKeeper = (*Client)(nil)
	_ wisp.Creator           = (*Client)(nil)

	_ wisp.PolicyReducer = (*Client)(nil)
)

// Dial connects to the server and reads its discovery document, which [Client.Discovery] returns. It fails when the
// server is not a wisp server speaking api v1.
func Dial(ctx context.Context, t Target) (*Client, error) {
	c := &Client{t: t, log: t.Logger}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	tr := &http.Transport{
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0, // waits answer when their condition holds
		DisableCompression:    true,
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	tr.Protocols = &protocols
	set := 0
	if t.Unix != "" {
		set++
		path := t.Unix
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return local.DialUnix(ctx, path) }
		c.base = "http://localhost"
	}
	if t.Pipe != "" {
		set++
		name := t.Pipe
		po := local.DialOptions{AllowLowerServer: t.AllowLowerServer}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return local.DialPipeWith(ctx, name, po)
		}
		c.base = "http://localhost"
	}
	if t.URL != "" {
		set++
		base, err := c.networkBase(t, tr)
		if err != nil {
			return nil, err
		}
		c.base = base
	}
	if set != 1 {
		return nil, api.Invalid("target", "set exactly one of Unix, Pipe, and URL")
	}
	c.transport = tr
	// Redirects are not followed: Wisp-Token headers would travel to wherever the server points.
	c.http = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	d, err := c.Discover(ctx)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, err
	}
	if d.Product != "wisp" || d.API != api.APIVersion {
		tr.CloseIdleConnections()
		return nil, fmt.Errorf("client: the server is %q with api %q, not wisp %s", d.Product, d.API, api.APIVersion)
	}
	c.disc = d
	return c, nil
}

func (c *Client) networkBase(t Target, tr *http.Transport) (string, error) {
	u, err := url.Parse(t.URL)
	if err != nil || u.Host == "" {
		return "", api.Invalid("url", "the URL %q has no host", t.URL)
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" {
		return "", api.Invalid("url", "the URL is the server's base, without path or query")
	}
	switch u.Scheme {
	case "https":
		cfg := &tls.Config{}
		if t.TLS != nil {
			cfg = t.TLS.Clone()
		}
		cfg.MinVersion = tls.VersionTLS13
		cfg.NextProtos = []string{"http/1.1"}
		if t.Pin != "" {
			pin, err := parsePin(t.Pin)
			if err != nil {
				return "", err
			}
			cfg.InsecureSkipVerify = true // the pin replaces chain verification
			cfg.VerifyConnection = func(cs tls.ConnectionState) error { return checkPin(cs.PeerCertificates, pin) }
		}
		tr.TLSClientConfig = cfg
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", api.Invalid("url", "plain http is only for loopback addresses; use https")
		}
		if t.Pin != "" {
			return "", api.Invalid("pin", "a pin needs an https URL")
		}
	default:
		return "", api.Invalid("url", "the URL scheme must be https")
	}
	return u.Scheme + "://" + u.Host, nil
}

func parsePin(s string) ([]byte, error) {
	s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "sha256:")
	pin, err := hex.DecodeString(strings.ReplaceAll(s, ":", ""))
	if err != nil || len(pin) != sha256.Size {
		return nil, api.Invalid("pin", "a pin is the hex SHA-256 of the server's public key")
	}
	return pin, nil
}

func checkPin(certs []*x509.Certificate, pin []byte) error {
	if len(certs) == 0 {
		return errors.New("client: the server sent no certificate")
	}
	sum := sha256.Sum256(certs[0].RawSubjectPublicKeyInfo)
	if !bytes.Equal(sum[:], pin) {
		return fmt.Errorf("client: the server's key %x does not match the pin", sum)
	}
	return nil
}

// PinOf returns the pin of a certificate, as Target.Pin takes it.
func PinOf(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Discovery returns the discovery document read by Dial.
func (c *Client) Discovery() api.Discovery { return c.disc }

// Close releases idle connections. Open streams stay open until they end.
func (c *Client) Close() error {
	c.transport.CloseIdleConnections()
	return nil
}

func (c *Client) header() http.Header {
	h := http.Header{}
	for i, t := range c.t.Tokens {
		if i == 0 {
			h.Set("Authorization", "Bearer "+t)
		} else {
			h.Add(wire.HeaderToken, t)
		}
	}
	return h
}

// request sends one REST request. body, when non-nil, is encoded as JSON; out, when non-nil, receives the answer.
func (c *Client) request(ctx context.Context, method, path string, q url.Values, body, out any, patch bool) error {
	_, err := c.requestStatus(ctx, method, path, q, body, out, patch)
	return err
}

// requestStatus is request that also returns the HTTP status of a successful answer.
func (c *Client) requestStatus(ctx context.Context, method, path string, q url.Values, body, out any, patch bool) (int, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		data, err := api.Encode(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, err
	}
	req.Header = c.header()
	if body != nil {
		ct := wire.ContentJSON
		if patch {
			ct = wire.ContentMergePatch
		}
		req.Header.Set("Content-Type", ct)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if errors.Is(err, local.ErrPeer) {
			// The cause stays reachable, so callers can tell a refused server (local.ErrLowerServer) apart.
			return 0, fmt.Errorf("%w: %w", api.Errorf(api.CodeForbidden, "the server failed the identity check"), err)
		}
		return 0, api.Errorf(api.CodeUnavailable, "reaching the server: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return 0, responseError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return resp.StatusCode, nil
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, api.Errorf(api.CodeUnavailable, "reading the answer: %v", err)
	}
	if err := api.DecodeLenient(data, out); err != nil {
		return 0, api.Errorf(api.CodeInternal, "the server's answer to %s %s is malformed: %v", method, path, err)
	}
	return resp.StatusCode, nil
}

// responseError turns a failed answer into the *api.Error it carries, or one derived from the status.
func responseError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var body api.ErrorBody
	if json.Unmarshal(data, &body) == nil && body.Error != nil && body.Error.Code != "" {
		e := body.Error
		if e.Class == "" || (e.Class != api.ClassInternal && e.Class.HTTPStatus() == http.StatusInternalServerError) {
			e.Class = e.Code.Class() // a class this client does not know: the code decides, unknown codes are internal
		}
		return e
	}
	code := statusCode(resp.StatusCode)
	return api.Errorf(code, "the server answered %s", resp.Status)
}

// statusCode picks the generic code of the class an HTTP status stands for.
func statusCode(status int) api.Code {
	switch status {
	case http.StatusBadRequest:
		return api.CodeBadRequest
	case http.StatusUnauthorized:
		return api.CodeUnauthorized
	case http.StatusForbidden:
		return api.CodeForbidden
	case http.StatusNotFound:
		return api.CodeNoRoute
	case http.StatusConflict:
		return api.CodeBusy
	case http.StatusPreconditionFailed:
		return api.CodeGuard
	case http.StatusRequestEntityTooLarge:
		return api.CodeTooLarge
	case http.StatusTooManyRequests:
		return api.CodeLimit
	case http.StatusUnprocessableEntity:
		return api.CodeUnsupported
	case http.StatusServiceUnavailable:
		return api.CodeUnavailable
	case http.StatusGatewayTimeout:
		return api.CodeTimeout
	}
	return api.CodeInternal
}

func encodeQuery(v any) (url.Values, error) {
	q, err := wire.EncodeQuery(v)
	if err != nil {
		return nil, api.Errorf(api.CodeInternal, "%v", err)
	}
	return q, nil
}

// dialStream opens a WebSocket stream at path.
func (c *Client) dialStream(ctx context.Context, path string, q url.Values) (stream.Conn, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	conn, _, err := ws.Dial(ctx, u, ws.DialOptions{HTTPClient: c.http, Header: c.header(),
		MaxFrameBytes: c.disc.Limits.MaxFrameBytes})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, ok := errors.AsType[*api.Error](err); ok {
			return nil, err
		}
		return nil, api.Errorf(api.CodeUnavailable, "opening the stream: %v", err)
	}
	return conn, nil
}

func (c *Client) streamOptions() stream.ClientOptions { return stream.ClientOptions{Logger: c.log} }

// Discover reads the discovery document.
func (c *Client) Discover(ctx context.Context) (api.Discovery, error) {
	var d api.Discovery
	err := c.request(ctx, http.MethodGet, "/v1", nil, nil, &d, false)
	return d, err
}

// Start starts a session and returns it by ID.
func (c *Client) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	s, _, err := c.StartCreated(ctx, spec)
	return s, err
}

// StartCreated is Start, and reports false when IfExistsKeep returned a running session (status 200, not 201).
func (c *Client) StartCreated(ctx context.Context, spec api.Spec) (wisp.Session, bool, error) {
	var info api.SessionInfo
	status, err := c.requestStatus(ctx, http.MethodPost, "/v1/sessions", nil, spec, &info, false)
	if err != nil {
		return nil, false, err
	}
	return c.Session(info.ID), status == http.StatusCreated, nil
}

// Session returns the session with the ID without a request.
func (c *Client) Session(id api.ID) wisp.Session {
	return &session{c: c, id: id, path: "/v1/sessions/" + url.PathEscape(string(id))}
}

// Resolve turns a session reference into the ID of the session it names now.
func (c *Client) Resolve(ctx context.Context, ref string) (api.ID, error) {
	if _, err := api.ParseRef(ref); err != nil {
		return "", api.Invalid("ref", "%v", err)
	}
	var info api.SessionInfo
	if err := c.request(ctx, http.MethodGet, refPath(ref), nil, nil, &info, false); err != nil {
		return "", err
	}
	return info.ID, nil
}

// refPath is the path of a session reference, with members in their group form.
func refPath(ref string) string {
	if g, m, ok := strings.Cut(ref, "/"); ok {
		return "/v1/groups/" + url.PathEscape(g) + "/members/" + url.PathEscape(m)
	}
	return "/v1/sessions/" + url.PathEscape(ref)
}

// List returns the sessions the filter matches.
func (c *Client) List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error) {
	q, err := encodeQuery(f)
	if err != nil {
		return nil, err
	}
	var out api.SessionList
	err = c.request(ctx, http.MethodGet, "/v1/sessions", q, nil, &out, false)
	return out.Sessions, err
}

// Events opens an events stream.
func (c *Client) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	q, err := encodeQuery(f)
	if err != nil {
		return nil, err
	}
	conn, err := c.dialStream(ctx, "/v1/events", q)
	if err != nil {
		return nil, err
	}
	return stream.DialEvents(ctx, conn, nil, c.streamOptions())
}

// Groups lists the groups.
func (c *Client) Groups(ctx context.Context) ([]api.GroupInfo, error) {
	var out api.GroupList
	err := c.request(ctx, http.MethodGet, "/v1/groups", nil, nil, &out, false)
	return out.Groups, err
}

func groupPath(name string) string { return "/v1/groups/" + url.PathEscape(name) }

// Group returns one group.
func (c *Client) Group(ctx context.Context, name string) (api.GroupInfo, error) {
	var g api.GroupInfo
	err := c.request(ctx, http.MethodGet, groupPath(name), nil, nil, &g, false)
	return g, err
}

// PutGroup declares a group.
func (c *Client) PutGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, error) {
	g, _, err := c.PutGroupCreated(ctx, name, spec)
	return g, err
}

// PutGroupCreated is PutGroup, and reports whether the server created the group (status 201, not 200).
func (c *Client) PutGroupCreated(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, bool, error) {
	var g api.GroupInfo
	status, err := c.requestStatus(ctx, http.MethodPut, groupPath(name), nil, spec, &g, false)
	return g, status == http.StatusCreated, err
}

// ReduceGroup lowers a group's policy (PATCH /v1/groups/{g}/policy); a value that would raise it fails with refused.
func (c *Client) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	var g api.GroupInfo
	err := c.request(ctx, http.MethodPatch, groupPath(name)+"/policy", nil, p, &g, false)
	return g, err
}

// DeleteGroup removes a group and its sessions.
func (c *Client) DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error {
	q, err := encodeQuery(o)
	if err != nil {
		return err
	}
	return c.request(ctx, http.MethodDelete, groupPath(name), q, nil, nil, false)
}

// Topics opens a group's topics stream.
func (c *Client) Topics(ctx context.Context, group string, o api.TopicOptions) (wisp.TopicStream, error) {
	q, err := encodeQuery(o)
	if err != nil {
		return nil, err
	}
	conn, err := c.dialStream(ctx, groupPath(group)+"/topics", q)
	if err != nil {
		return nil, err
	}
	return stream.DialTopics(ctx, conn, nil, c.streamOptions())
}

// Daemon returns the server's diagnostics.
func (c *Client) Daemon(ctx context.Context) (api.DaemonInfo, error) {
	var d api.DaemonInfo
	err := c.request(ctx, http.MethodGet, "/v1/daemon", nil, nil, &d, false)
	return d, err
}

// Shutdown asks a standalone server to shut down.
func (c *Client) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	return c.request(ctx, http.MethodPost, "/v1/daemon/shutdown", nil, r, nil, false)
}

// UpgradeSessions moves every running session's holder to the binary new holders start from (wisp.SessionUpgrader).
func (c *Client) UpgradeSessions(ctx context.Context) ([]api.SessionUpgrade, error) {
	var out api.SessionUpgrades
	err := c.request(ctx, http.MethodPost, "/v1/daemon/upgrade", nil, nil, &out, false)
	return out.Upgrades, err
}

// DaemonTokens lists the daemon tokens, without secrets.
func (c *Client) DaemonTokens(ctx context.Context) ([]api.TokenInfo, error) {
	var out api.TokenList
	err := c.request(ctx, http.MethodGet, "/v1/daemon/tokens", nil, nil, &out, false)
	return out.Tokens, err
}

// AddDaemonToken adds a daemon token.
func (c *Client) AddDaemonToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	var info api.TokenInfo
	err := c.request(ctx, http.MethodPost, "/v1/daemon/tokens", nil, t, &info, false)
	return info, err
}

// DeleteDaemonToken removes a daemon token.
func (c *Client) DeleteDaemonToken(ctx context.Context, label string) error {
	return c.request(ctx, http.MethodDelete, "/v1/daemon/tokens/"+url.PathEscape(label), nil, nil, nil, false)
}

// IssueLogin asks the server for a single-use browser login code of its network listener.
func (c *Client) IssueLogin(ctx context.Context) (api.LoginCode, error) {
	var code api.LoginCode
	err := c.request(ctx, http.MethodPost, "/v1/daemon/login", nil, nil, &code, false)
	return code, err
}

// Self returns the session of the self credential in Target.Tokens.
func (c *Client) Self(ctx context.Context) (api.SessionInfo, error) {
	var info api.SessionInfo
	err := c.request(ctx, http.MethodGet, "/v1/self", nil, nil, &info, false)
	return info, err
}

// PatchSelf sets the allowed meta keys and the attention flag of the self credential's session.
func (c *Client) PatchSelf(ctx context.Context, p api.SelfPatch) (api.SessionInfo, error) {
	var info api.SessionInfo
	err := c.request(ctx, http.MethodPatch, "/v1/self", nil, p, &info, true)
	return info, err
}
