package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// session is a remote wisp.Session, addressed by ID.
type session struct {
	c    *Client
	id   api.ID
	path string
}

var (
	_ wisp.Session     = (*session)(nil)
	_ wisp.TokenKeeper = (*session)(nil)
	_ wisp.Locker      = (*session)(nil)
)

func (s *session) ID() api.ID { return s.id }

func (s *session) info(ctx context.Context, method, suffix string, body any, patch bool) (api.SessionInfo, error) {
	var info api.SessionInfo
	err := s.c.request(ctx, method, s.path+suffix, nil, body, &info, patch)
	return info, err
}

func (s *session) Status(ctx context.Context) (api.SessionInfo, error) {
	return s.info(ctx, http.MethodGet, "", nil, false)
}

func (s *session) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	return s.info(ctx, http.MethodPatch, "", p, true)
}

func (s *session) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	q, err := encodeQuery(v)
	if err != nil {
		return api.Screen{}, err
	}
	var scr api.Screen
	err = s.c.request(ctx, http.MethodGet, s.path+"/screen", q, nil, &scr, false)
	return scr, err
}

func (s *session) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	var r api.WaitResult
	err := s.c.request(ctx, http.MethodPost, s.path+"/wait", nil, u, &r, false)
	return r, err
}

func (s *session) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	var r api.InputResult
	err := s.c.request(ctx, http.MethodPost, s.path+"/input", nil, b, &r, false)
	return r, err
}

func (s *session) Resize(ctx context.Context, cols, rows int) error {
	return s.c.request(ctx, http.MethodPost, s.path+"/resize", nil, api.Resize{Cols: cols, Rows: rows}, nil, false)
}

func (s *session) Stop(ctx context.Context, o api.StopOptions) error {
	return s.c.request(ctx, http.MethodPost, s.path+"/stop", nil, o, nil, false)
}

func (s *session) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	return s.info(ctx, http.MethodPost, "/respawn", o, false)
}

func (s *session) Remove(ctx context.Context, o api.RemoveOptions) error {
	q, err := encodeQuery(o)
	if err != nil {
		return err
	}
	return s.c.request(ctx, http.MethodDelete, s.path, q, nil, nil, false)
}

func (s *session) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	return s.info(ctx, http.MethodPost, "/ack", a, false)
}

func (s *session) Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error) {
	v, err := encodeQuery(q)
	if err != nil {
		return nil, err
	}
	var out api.CommandList
	err = s.c.request(ctx, http.MethodGet, s.path+"/commands", v, nil, &out, false)
	return out.Commands, err
}

func (s *session) Alerts(ctx context.Context) ([]api.Alert, error) {
	var out api.AlertList
	err := s.c.request(ctx, http.MethodGet, s.path+"/alerts", nil, nil, &out, false)
	return out.Alerts, err
}

func (s *session) PutAlert(ctx context.Context, a api.Alert) error {
	return s.c.request(ctx, http.MethodPut, s.path+"/alerts/"+url.PathEscape(a.Name), nil, a, nil, false)
}

func (s *session) DeleteAlert(ctx context.Context, name string) error {
	return s.c.request(ctx, http.MethodDelete, s.path+"/alerts/"+url.PathEscape(name), nil, nil, nil, false)
}

func (s *session) recording(ctx context.Context, method, suffix string, body any) (api.Recording, error) {
	var r api.Recording
	err := s.c.request(ctx, method, s.path+"/recording"+suffix, nil, body, &r, false)
	return r, err
}

func (s *session) Recording(ctx context.Context) (api.Recording, error) {
	return s.recording(ctx, http.MethodGet, "", nil)
}

func (s *session) StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error) {
	return s.recording(ctx, http.MethodPut, "", spec)
}

func (s *session) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	return s.c.request(ctx, http.MethodPost, s.path+"/recording/mark", nil, m, nil, false)
}

func (s *session) RotateRecording(ctx context.Context) (api.Recording, error) {
	return s.recording(ctx, http.MethodPost, "/rotate", nil)
}

func (s *session) StopRecording(ctx context.Context) (api.Recording, error) {
	return s.recording(ctx, http.MethodDelete, "", nil)
}

func (s *session) Clients(ctx context.Context) ([]api.ClientInfo, error) {
	var out api.ClientList
	err := s.c.request(ctx, http.MethodGet, s.path+"/clients", nil, nil, &out, false)
	return out.Clients, err
}

func (s *session) Detach(ctx context.Context, client api.ID) error {
	return s.c.request(ctx, http.MethodDelete, s.path+"/clients/"+url.PathEscape(string(client)), nil, nil, nil, false)
}

// Tokens lists the session's tokens (feature locks).
func (s *session) Tokens(ctx context.Context) ([]api.TokenInfo, error) {
	var out api.TokenList
	err := s.c.request(ctx, http.MethodGet, s.path+"/tokens", nil, nil, &out, false)
	return out.Tokens, err
}

// AddToken adds a token to the session.
func (s *session) AddToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	var info api.TokenInfo
	err := s.c.request(ctx, http.MethodPost, s.path+"/tokens", nil, t, &info, false)
	return info, err
}

// DeleteToken removes a token from the session.
func (s *session) DeleteToken(ctx context.Context, label string) error {
	return s.c.request(ctx, http.MethodDelete, s.path+"/tokens/"+url.PathEscape(label), nil, nil, nil, false)
}

// Lock locks the session with the spec's tokens.
func (s *session) Lock(ctx context.Context, spec api.LockSpec) (api.SessionInfo, error) {
	var info api.SessionInfo
	err := s.c.request(ctx, http.MethodPut, s.path+"/lock", nil, spec, &info, false)
	return info, err
}

// Unlock removes the session's lock.
func (s *session) Unlock(ctx context.Context) (api.SessionInfo, error) {
	var info api.SessionInfo
	err := s.c.request(ctx, http.MethodDelete, s.path+"/lock", nil, nil, &info, false)
	return info, err
}

func (s *session) openStream(ctx context.Context, suffix string, opts any) (stream.Conn, error) {
	q, err := encodeQuery(opts)
	if err != nil {
		return nil, err
	}
	return s.c.dialStream(ctx, s.path+suffix, q)
}

func (s *session) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	conn, err := s.openStream(ctx, "/attach", o)
	if err != nil {
		return nil, err
	}
	return stream.DialAttachment(ctx, conn, nil, s.c.streamOptions())
}

func (s *session) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	conn, err := s.openStream(ctx, "/feed", o)
	if err != nil {
		return nil, err
	}
	return stream.DialFeed(ctx, conn, nil, s.c.streamOptions())
}

func (s *session) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	conn, err := s.openStream(ctx, "/lease", o)
	if err != nil {
		return nil, err
	}
	return stream.DialLease(ctx, conn, nil, s.c.streamOptions())
}
