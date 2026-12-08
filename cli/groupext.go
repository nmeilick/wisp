package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/ext/lua"
)

// groupExtensions reads extension files for a group: each FILE is one extension named after it without ".lua". A
// group's extension is one source, so modules are not offered here.
func (a *app) groupExtensions(files []string) ([]api.Extension, error) {
	var out []api.Extension
	for _, f := range files {
		if strings.Contains(f, ",") {
			return nil, usage("--script %q: a group's extension is one file", f)
		}
		exts, err := loadExtensions([]string{f}, a.cfg.Getwd)
		if err != nil {
			return nil, err
		}
		out = append(out, api.Extension{Name: exts[0].Name, Source: exts[0].Modules[0].Source})
	}
	return out, nil
}

// parseAllow sets policy values from KEY=VALUE pairs as --allow takes them.
func parseAllow(p *api.GroupPolicy, pairs []string) error {
	for _, pair := range pairs {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || v == "" {
			return usage("%q: expected KEY=VALUE", pair)
		}
		switch k {
		case "start":
			p.Start = v
		case "read":
			p.Read = v
		case "type":
			p.Type = v
		case "manage":
			p.Manage = v
		case "clipboard":
			switch v {
			case "off", "strip":
				p.Clipboard = api.ClipboardStrip
			case "on", "allow":
				p.Clipboard = api.ClipboardAllow
			default:
				return usage("clipboard=%q: expected on or off", v)
			}
		default:
			return usage("unknown policy key %q: expected start, read, type, manage, or clipboard", k)
		}
	}
	return nil
}

// requireFeatures fails when the server lacks a feature the scripts need.
func requireFeatures(ctx context.Context, svc wisp.Service, features []string) error {
	if len(features) == 0 {
		return nil
	}
	d, err := svc.Discover(ctx)
	if err != nil {
		return err
	}
	for _, f := range features {
		if !d.HasFeature(f) {
			return fail("the server lacks the feature %q that the scripts need", f)
		}
	}
	return nil
}

// groupExtCommands are group new, script, and reduce.
func (a *app) groupExtCommands() []*cobra.Command {
	var scripts, allow, requires []string
	var clipboard, newJSON bool
	var ifExists string
	newCmd := &cobra.Command{
		Use:   "new NAME [--script FILE]... [--allow KEY=VALUE]... [--clipboard] [--requires FEATURE]...",
		Short: "make a group with its scripts and what they may do",
		Long: `Makes a group without a start file. The script files are read once and kept with the group as its extensions,
each named after its file; every drawn attach of the group runs them. It fails when the group exists, unless
--if-exists keep (use it as it is) or replace (stop and remove its sessions, and make it anew).

--allow sets what the scripts may do, each key's values lowest first:
  start   none, listed (default): start and respawn listed members
  read    none, screen (default): read the members' screens
  type    none, prompt, keys, free (default): type into members
  manage  none, remove (default): remove members
--clipboard lets the members write the clipboard. --requires names features the scripts need.`,
		Example: `  wisp group new ops --script bar.lua --allow type=none`,
		Args:    exactArgs(1, "the group's NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if err := api.CheckName(name); err != nil {
				return usage("group name %q: %v", name, err)
			}
			switch ifExists {
			case "", "fail", "keep", "replace":
			default:
				return usage("--if-exists %q: expected fail, keep, or replace", ifExists)
			}
			var spec api.GroupSpec
			if err := parseAllow(&spec.Policy, allow); err != nil {
				return err
			}
			if clipboard {
				spec.Policy.Clipboard = api.ClipboardAllow
			}
			exts, err := a.groupExtensions(scripts)
			if err != nil {
				return err
			}
			spec.Extensions = exts
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			if err := requireFeatures(ctx, svc, requires); err != nil {
				return err
			}
			if _, err := svc.Group(ctx, name); err == nil {
				switch ifExists {
				case "", "fail":
					return exitWith(exitError1, "group %s exists; --if-exists keep uses it, replace makes it anew", name)
				case "keep":
					g, err := svc.Group(ctx, name)
					if err != nil {
						return err
					}
					if newJSON {
						return a.printJSON(g)
					}
					return nil
				case "replace":
					if err := svc.DeleteGroup(ctx, name, api.RemoveOptions{Force: true}); err != nil {
						return err
					}
				}
			}
			g, err := svc.PutGroup(ctx, name, spec)
			if err != nil {
				return err
			}
			if newJSON {
				return a.printJSON(g)
			}
			return nil
		},
	}
	nf := newCmd.Flags()
	nf.StringArrayVar(&scripts, "script", nil, "a Lua extension FILE for the group's attaches")
	nf.StringArrayVar(&allow, "allow", nil, "what the scripts may do, KEY=VALUE")
	nf.BoolVar(&clipboard, "clipboard", false, "let the members write the clipboard")
	nf.StringArrayVar(&requires, "requires", nil, "a feature the scripts need")
	nf.StringVar(&ifExists, "if-exists", "", "when the group exists: fail (default), keep, or replace")
	nf.BoolVarP(&newJSON, "json", "j", false, "print the group as JSON")

	var scriptJSON bool
	scriptCmd := &cobra.Command{
		Use:   "script NAME FILE...",
		Short: "replace a group's scripts",
		Long:  `Replaces the group's extensions with the files; attaches that show the group load them again.`,
		Args:  minArgs(2, "the group's NAME and a FILE"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			exts, err := a.groupExtensions(args[1:])
			if err != nil {
				return err
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			g, err := svc.Group(ctx, args[0])
			if err != nil {
				return err
			}
			g, err = svc.PutGroup(ctx, args[0], api.GroupSpec{Members: g.Members, Policy: g.Policy, Extensions: exts})
			if err != nil {
				return err
			}
			if scriptJSON {
				return a.printJSON(g)
			}
			return nil
		},
	}
	scriptCmd.Flags().BoolVarP(&scriptJSON, "json", "j", false, "print the group as JSON")

	var reduceJSON bool
	reduceCmd := &cobra.Command{
		Use:   "reduce NAME KEY=VALUE...",
		Short: "lower what a group's scripts may do",
		Long: `Lowers policy values (the keys of 'group new --allow'; clipboard=off turns the clipboard off). One that would
raise a value fails and changes nothing.`,
		Example: `  wisp group reduce ops type=none`,
		Args:    minArgs(2, "the group's NAME and KEY=VALUE"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var p api.GroupPolicy
			if err := parseAllow(&p, args[1:]); err != nil {
				return err
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			r, ok := svc.(wisp.PolicyReducer)
			if !ok {
				return fail("this server cannot lower a group's policy")
			}
			g, err := r.ReduceGroup(ctx, args[0], p)
			if err != nil {
				return err
			}
			if reduceJSON {
				return a.printJSON(g)
			}
			return nil
		},
	}
	reduceCmd.Flags().BoolVarP(&reduceJSON, "json", "j", false, "print the group as JSON")
	return []*cobra.Command{newCmd, scriptCmd, reduceCmd}
}

// denyAll refuses every call; script check only compiles.
type denyAll struct{}

func (denyAll) Authorize(context.Context, api.Principal, api.Action, api.Target) error {
	return api.Errorf(api.CodeForbidden, "checking only")
}

func (a *app) scriptCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "script",
		Short: "check Lua extensions for the drawn attach",
		Long: `'attach <session> --script FILE' and 'attach --group NAME' run Lua 5.4 extensions in the drawn attach: they draw
bands beside the sessions and layers over them, bind keys and actions, and talk to the group's topics. An extension
has base (without dofile, loadfile, collectgarbage, or binary chunks), string, table, math, utf8, coroutine, and
os.clock and os.time, and no io, package, or debug; its API is the wisp table (docs/extensions.md).`,
	}
	var jsonOut bool
	check := &cobra.Command{
		Use:   "check FILE...",
		Short: "compile extension files and report errors",
		Long: `Compiles each FILE (FILE,MODULE.lua,... for an extension with modules) as the drawn attach would, without running
it. exit codes: 0 all compiled; 1 one failed.`,
		Args: minArgs(1, "a FILE"),
		RunE: func(cmd *cobra.Command, args []string) error {
			failed := false
			var results []map[string]any
			for _, spec := range args {
				res := map[string]any{"file": spec, "ok": true}
				exts, err := loadExtensions([]string{spec}, a.cfg.Getwd)
				if err == nil {
					_, err = lua.New(lua.Config{Name: exts[0].Name, Modules: exts[0].Modules, Authorizer: denyAll{}})
				}
				if err != nil {
					failed = true
					res["ok"], res["error"] = false, err.Error()
					if !jsonOut {
						fmt.Fprintf(a.stderr, "%s: %v\n", spec, err)
					}
				} else if !jsonOut {
					fmt.Fprintf(a.stdout, "%s: ok\n", spec)
				}
				results = append(results, res)
			}
			if jsonOut {
				if err := a.printJSON(map[string]any{"results": results}); err != nil {
					return err
				}
			}
			if failed {
				return exitWith(exitError1, "")
			}
			return nil
		},
	}
	check.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the results as JSON")
	cmd.AddCommand(check)
	return cmd
}
