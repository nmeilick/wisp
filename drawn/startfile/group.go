package startfile

import (
	"fmt"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// GroupPlan is a group block made ready to declare and start.
type GroupPlan struct {
	Name string
	// Spec declares the group. Every member is listed as Later, because members start through their start blocks'
	// steps (with Plan and Run as members of the group), never by the manager alone.
	Spec api.GroupSpec
	// Start lists the members that start with the group, in order.
	Start []string
	// Scripts are the extension files, relative to the start file's folder; the first is the main one.
	Scripts []string
	// Requires lists features the scripts need.
	Requires []string
}

// Group turns the group block name into a GroupPlan. shell is the program of members whose start block names no
// command. read returns a script's source by its path as the block names it; with it, the scripts become the
// spec's extensions, named by their file names without ".lua".
func (f *File) Group(name string, shell []string, read func(path string) (string, error)) (*GroupPlan, error) {
	b := f.GroupFor(name)
	if b == nil {
		return nil, &PlanError{Path: f.Path, Text: fmt.Sprintf("no group '%s'", name)}
	}
	if b.Problem != nil {
		return nil, &PlanError{Path: f.Path, Line: b.Problem.Line, Text: b.Problem.Text}
	}
	g := &GroupPlan{Name: name, Scripts: b.Group.Scripts, Requires: b.Group.Requires}
	if !b.Object {
		return nil, &PlanError{Path: f.Path, Line: b.Line,
			Text: fmt.Sprintf("'group %s' on one line starts its ids together and declares no group", name)}
	}
	if b.Group.SessionSocket {
		return nil, &PlanError{Path: f.Path, Line: b.Line,
			Text: "session-socket is not offered: a member that needs the server uses the self endpoint (policy self_meta)"}
	}
	for _, pair := range b.Group.Allow {
		k, v, _ := strings.Cut(pair, "=")
		switch k {
		case "start":
			g.Spec.Policy.Start = v
		case "read":
			g.Spec.Policy.Read = v
		case "type":
			g.Spec.Policy.Type = v
		case "manage":
			g.Spec.Policy.Manage = v
		case "clipboard":
			g.Spec.Policy.Clipboard = api.Clipboard(v)
		}
	}
	if b.Group.Clipboard {
		g.Spec.Policy.Clipboard = api.ClipboardAllow
	}
	for _, id := range append(append([]string(nil), b.Group.Members...), b.Group.Later...) {
		if isPattern(id) {
			continue
		}
		p, err := f.Plan(id)
		if err != nil {
			return nil, err
		}
		argv := p.Command
		if len(argv) == 0 {
			argv = shell
		}
		g.Spec.Members = append(g.Spec.Members, api.MemberSpec{Member: id, Later: true,
			Program: api.Program{Argv: argv, Dir: p.Dir}, Cols: p.Cols, Rows: p.Rows})
	}
	g.Start = append(g.Start, b.Group.Members...)
	if read != nil {
		for _, path := range b.Group.Scripts {
			src, err := read(path)
			if err != nil {
				return nil, fmt.Errorf("script %s: %w", path, err)
			}
			g.Spec.Extensions = append(g.Spec.Extensions, api.Extension{Name: strings.TrimSuffix(baseName(path), ".lua"), Source: src})
		}
	}
	return g, nil
}
