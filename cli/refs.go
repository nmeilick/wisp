package cli

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// isPattern reports a reference with glob characters, which picks every session whose name matches.
func isPattern(ref string) bool { return strings.ContainsAny(ref, "*?") }

// checkRef refuses a reference that can never name a session, before anything reaches the server.
func checkRef(ref string) error {
	if isPattern(ref) {
		for i := 0; i < len(ref); i++ {
			c := ref[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._-/*?", c) >= 0) {
				return usage("pattern %q: only name characters, '/', '*', and '?'", ref)
			}
		}
		return nil
	}
	if _, err := api.ParseRef(ref); err != nil {
		return usage("%v", err)
	}
	return nil
}

// session resolves one reference to a session handle. A pattern must match exactly one session.
func (a *app) session(ctx context.Context, ref string) (wisp.Session, error) {
	if err := checkRef(ref); err != nil {
		return nil, err
	}
	svc, err := a.service(ctx)
	if err != nil {
		return nil, err
	}
	if !isPattern(ref) {
		id, err := svc.Resolve(ctx, ref)
		if err != nil {
			return nil, err
		}
		return svc.Session(id), nil
	}
	matches, err := matchPattern(ctx, svc, ref)
	if err != nil {
		return nil, err
	}
	switch len(matches) {
	case 0:
		return nil, api.Errorf(api.CodeNoSession, "no session matches %q", ref)
	case 1:
		return svc.Session(matches[0].ID), nil
	}
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, sessionLabel(m))
	}
	return nil, fail("%q matches %d sessions (%s); give one", ref, len(matches), strings.Join(names, ", "))
}

// matchPattern lists the sessions a pattern picks. "*" picks every session, also unnamed ones; other patterns match
// names.
func matchPattern(ctx context.Context, svc wisp.Service, pattern string) ([]api.SessionInfo, error) {
	all, err := svc.List(ctx, api.Filter{})
	if err != nil {
		return nil, err
	}
	if pattern == "*" {
		return all, nil
	}
	var out []api.SessionInfo
	for _, s := range all {
		if s.Name != "" {
			if ok, _ := path.Match(pattern, s.Name); ok {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// picked is one session a multi-session command acts on, with the reference that picked it.
type picked struct {
	ref  string
	id   api.ID
	info api.SessionInfo
}

// pickOptions say which sessions patterns skip.
type pickOptions struct {
	// keep reports whether a pattern keeps a matching session; nil keeps all.
	keep func(api.SessionInfo) bool
	// lenient lets a pattern match nothing and skips references that resolve to nothing.
	lenient bool
}

// pick resolves references, patterns included, to distinct sessions in the order given. Failures of single
// references come back per reference in errs, so the others still run.
func (a *app) pick(ctx context.Context, refs []string, o pickOptions) ([]picked, map[string]error, error) {
	for _, r := range refs {
		if err := checkRef(r); err != nil {
			return nil, nil, err
		}
	}
	svc, err := a.service(ctx)
	if err != nil {
		return nil, nil, err
	}
	seen := map[api.ID]bool{}
	var out []picked
	errs := map[string]error{}
	for _, ref := range refs {
		if !isPattern(ref) {
			id, err := svc.Resolve(ctx, ref)
			if err != nil {
				if !o.lenient || !isNotFound(err) {
					errs[ref] = err
				}
				continue
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, picked{ref: ref, id: id})
			}
			continue
		}
		matches, err := matchPattern(ctx, svc, ref)
		if err != nil {
			return nil, nil, err
		}
		n := 0
		for _, m := range matches {
			if o.keep != nil && !o.keep(m) {
				continue
			}
			n++
			if !seen[m.ID] {
				seen[m.ID] = true
				out = append(out, picked{ref: ref, id: m.ID, info: m})
			}
		}
		if n == 0 && !o.lenient {
			errs[ref] = api.Errorf(api.CodeNoSession, "no session matches %q", ref)
		}
	}
	return out, errs, nil
}

func isNotFound(err error) bool {
	e := api.AsError(err)
	return e != nil && e.Class == api.ClassNotFound
}

// result is one line of the {"results": [...]} answer of multi-session commands.
type result struct {
	Ref   string   `json:"ref"`
	ID    api.ID   `json:"id,omitzero"`
	OK    bool     `json:"ok"`
	Code  api.Code `json:"code,omitzero"`
	Error string   `json:"error,omitzero"`
}

// finishResults prints the results (JSON or failures on stderr) and returns the command's error: nil when all
// succeeded, exit 4 when every failure was an ended session and endedIs4 is set, else exit 1.
func (a *app) finishResults(results []result, jsonOut, endedIs4 bool) error {
	if jsonOut {
		if err := a.printJSON(map[string]any{"results": results}); err != nil {
			return err
		}
	}
	failed, ended := 0, 0
	for _, r := range results {
		if r.OK {
			continue
		}
		failed++
		if r.Code == api.CodeEnded {
			ended++
		}
		if !jsonOut {
			fmt.Fprintf(a.stderr, "%s: %s: %s\n", a.name, r.Ref, r.Error)
		}
	}
	switch {
	case failed == 0:
		return nil
	case endedIs4 && ended == failed:
		return exitWith(exitEnded, "")
	default:
		return exitWith(exitError1, "")
	}
}

func resultOf(ref string, id api.ID, err error) result {
	r := result{Ref: ref, ID: id, OK: err == nil}
	if err != nil {
		e := api.AsError(err)
		r.Code = e.Code
		r.Error = describeAPIError(e)
	}
	return r
}
