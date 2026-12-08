package cli

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
)

func (a *app) groupCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "group",
		Aliases: []string{"groups"},
		Short:   "groups of sessions and their topics",
		Long: `A group is a label on sessions ('run --group NAME' makes members named GROUP/MEMBER) plus topics on the
server, through which a controller and the group's displays talk: a push is retained state every display receives,
a call expects one reply, and an emit is an event displays send to controllers and observers. A group declared with
'group apply' also lists the commands its members run and its policy.`,
		Args: noArgs,
	}
	var listJSON bool
	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "list the groups",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			gs, err := svc.Groups(ctx)
			if err != nil {
				return err
			}
			if listJSON {
				if gs == nil {
					gs = []api.GroupInfo{}
				}
				return a.printJSON(api.GroupList{Groups: gs})
			}
			rows := [][]string{{"GROUP", "SESSIONS", "DISPLAYS", "CONTROLLERS", "MEMBERS"}}
			for _, g := range gs {
				var members []string
				for _, s := range g.Sessions {
					members = append(members, s.Member)
				}
				rows = append(rows, []string{g.Name, fmt.Sprint(len(g.Sessions)), fmt.Sprint(g.State.Displays),
					fmt.Sprint(g.State.Controllers), strings.Join(members, ",")})
			}
			table(a.stdout, rows)
			return nil
		},
	}
	list.Flags().BoolVarP(&listJSON, "json", "j", false, `print {"groups": [...]}`)
	var showJSON bool
	show := &cobra.Command{
		Use:   "show NAME",
		Short: "show one group",
		Args:  exactArgs(1, "the group's NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			g, err := svc.Group(ctx, args[0])
			if err != nil {
				return err
			}
			if showJSON {
				return a.printJSON(g)
			}
			rows := [][]string{{"group:", g.Name}}
			if g.Declared {
				rows = append(rows, []string{"declared:", "yes"})
			}
			rows = append(rows, []string{"displays:", fmt.Sprintf("%d (keyboard %s)", g.State.Displays, orDash(string(g.State.Keyboard)))})
			rows = append(rows, []string{"controllers:", fmt.Sprint(g.State.Controllers)})
			for _, m := range g.Members {
				rows = append(rows, []string{"listed " + m.Member + ":", argvString(m.Program.Argv)})
			}
			for _, s := range g.Sessions {
				rows = append(rows, []string{"member " + s.Member + ":", fmt.Sprintf("%s %s", s.ID, s.State)})
			}
			if len(g.Topics) > 0 {
				rows = append(rows, []string{"topics:", strings.Join(g.Topics, ", ")})
			}
			table(a.stdout, rows)
			return nil
		},
	}
	show.Flags().BoolVarP(&showJSON, "json", "j", false, "print the group as JSON")
	var file string
	var members []string
	var applyJSON bool
	apply := &cobra.Command{
		Use:   "apply NAME [-f FILE] [--member M=CMD]...",
		Short: "declare a group: its members' commands and its policy",
		Long: `Makes the group match a spec, creating it if needed: members the spec no longer lists are stopped and
removed, listed members that do not run are started (unless "later"). The spec comes from FILE (JSON, or TOML when
the name ends in .toml; '-' reads stdin), in the form of the API's GroupSpec, and --member M=CMD adds members whose
command is split at spaces.`,
		Example: `  wisp group apply dev --member editor='vim' --member shell='bash -l'
  wisp group apply dev -f dev.toml`,
		Args: exactArgs(1, "the group's NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := api.CheckName(args[0]); err != nil {
				return usage("group name %q: %v", args[0], err)
			}
			var spec api.GroupSpec
			if file != "" {
				var err error
				if spec, err = a.readGroupSpec(file); err != nil {
					return err
				}
			}
			for _, m := range members {
				name, command, err := parseKV(m, "--member")
				if err != nil {
					return usage("%v", err)
				}
				argv := strings.Fields(command)
				if len(argv) == 0 {
					return usage("--member %q needs a command", m)
				}
				spec.Members = append(spec.Members, api.MemberSpec{Member: name, Program: api.Program{Argv: argv}})
			}
			if err := spec.Validate(api.DefaultLimits()); err != nil {
				return usage("%s", describeAPIError(api.AsError(err)))
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			g, err := svc.PutGroup(ctx, args[0], spec)
			if err != nil {
				return err
			}
			if applyJSON {
				return a.printJSON(g)
			}
			return nil
		},
	}
	apply.Flags().StringVarP(&file, "file", "f", "", "read the GroupSpec from FILE (JSON or .toml; '-' for stdin)")
	apply.Flags().StringArrayVar(&members, "member", nil, "a listed member M running CMD")
	apply.Flags().BoolVarP(&applyJSON, "json", "j", false, "print the group as JSON")
	var force bool
	remove := &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "remove a group and its sessions",
		Args:    exactArgs(1, "the group's NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			return svc.DeleteGroup(ctx, args[0], api.RemoveOptions{Force: force})
		},
	}
	remove.Flags().BoolVarP(&force, "force", "f", false, "stop running members first")
	var callTimeout time.Duration
	ctFlag := durationFlag{d: &callTimeout}
	push := &cobra.Command{
		Use:     "push NAME TOPIC [JSON]",
		Short:   "push retained state to the group's displays",
		Long:    `Sends JSON (an argument, or stdin when left out) as the newest state of TOPIC; displays that show the group get it now and on start.`,
		Example: `  wisp group push dev status '{"build":"ok"}'`,
		Args:    rangeArgs(2, 3, "the group's NAME and a TOPIC"),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := a.topicData(args, 2)
			if err != nil {
				return err
			}
			return a.withTopics(cmd.Context(), args[0], api.TopicController, func(ctx context.Context, ts topicStream) error {
				return ts.Send(ctx, api.Push{Topic: args[1], Data: data})
			})
		},
	}
	call := &cobra.Command{
		Use:     "call NAME TOPIC [JSON]",
		Short:   "call the display that holds the group's keyboard and print its reply",
		Example: `  wisp group call dev pick '{"items":["a","b"]}' -t 1m`,
		Args:    rangeArgs(2, 3, "the group's NAME and a TOPIC"),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := a.topicData(args, 2)
			if err != nil {
				return err
			}
			return a.withTopics(cmd.Context(), args[0], api.TopicController, func(ctx context.Context, ts topicStream) error {
				c := api.Call{Topic: args[1], ID: 1, Data: data, Timeout: api.Duration(callTimeout)}
				if err := ts.Send(ctx, c); err != nil {
					return err
				}
				for {
					f, err := ts.Recv(ctx)
					if err != nil {
						return err
					}
					switch fr := f.(type) {
					case api.Reply:
						if fr.ReplyTo != 1 {
							continue
						}
						if fr.Error != nil {
							return fr.Error
						}
						fmt.Fprintf(a.stdout, "%s\n", fr.Data)
						return nil
					case api.ErrorFrame:
						return fr.Error
					case api.End:
						if fr.Error != nil {
							return fr.Error
						}
						return fail("the topics stream ended (%s)", fr.Reason)
					}
				}
			})
		},
	}
	call.Flags().VarP(&ctFlag, "timeout", "t", "how long the display may take (default 10s)")
	var count int
	watch := &cobra.Command{
		Use:   "watch NAME",
		Short: "print what the group's displays emit, and who is connected",
		Args:  exactArgs(1, "the group's NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.withTopics(cmd.Context(), args[0], api.TopicObserver, func(ctx context.Context, ts topicStream) error {
				n := 0
				for count == 0 || n < count {
					f, err := ts.Recv(ctx)
					if err == io.EOF {
						return nil
					}
					if err != nil {
						return err
					}
					switch fr := f.(type) {
					case api.Emit:
						fmt.Fprintf(a.stdout, "emit %s: %s\n", fr.Topic, fr.Data)
						n++
					case api.GroupState:
						fmt.Fprintf(a.stdout, "group displays=%d controllers=%d keyboard=%s\n", fr.Displays, fr.Controllers,
							orDash(string(fr.Keyboard)))
						n++
					case api.Dropped:
						fmt.Fprintf(a.stdout, "dropped %d\n", fr.Count)
					case api.End:
						return nil
					}
				}
				return nil
			})
		},
	}
	watch.Flags().IntVar(&count, "count", 0, "exit after N lines")
	cmd.AddCommand(list, show, apply)
	cmd.AddCommand(a.groupExtCommands()...)
	cmd.AddCommand(push, call, watch, remove)
	return cmd
}

type topicStream interface {
	Send(ctx context.Context, f api.Frame) error
	Recv(ctx context.Context) (api.Frame, error)
}

func (a *app) withTopics(ctx context.Context, group string, role api.TopicRole, fn func(context.Context, topicStream) error) error {
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	ts, err := svc.Topics(ctx, group, api.TopicOptions{Role: role, Label: a.name + " cli"})
	if err != nil {
		return err
	}
	defer func() { _ = ts.Close(context.WithoutCancel(ctx)) }()
	return fn(ctx, ts)
}

// topicData reads the JSON of a push or call from the argument at i or stdin, and checks it is JSON.
func (a *app) topicData(args []string, i int) (jsontext.Value, error) {
	var raw []byte
	if len(args) > i {
		raw = []byte(args[i])
	} else {
		b, err := readLimited(a.stdin, 256<<10)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	v := jsontext.Value(strings.TrimSpace(string(raw)))
	if !v.IsValid() {
		return nil, usage("the data is not valid JSON")
	}
	return v, nil
}

func (a *app) readGroupSpec(file string) (api.GroupSpec, error) {
	var spec api.GroupSpec
	var data []byte
	var err error
	if file == "-" {
		data, err = readLimited(a.stdin, 1<<20)
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return spec, fail("%v", err)
	}
	if strings.HasSuffix(strings.ToLower(file), ".toml") {
		var generic map[string]any
		if _, err := toml.Decode(string(data), &generic); err != nil {
			return spec, usage("%s: %v", file, err)
		}
		b, err := api.Encode(generic)
		if err != nil {
			return spec, fail("%v", err)
		}
		data = b
	}
	if err := api.Decode(data, &spec); err != nil {
		return spec, usage("%s: %s", file, describeAPIError(api.AsError(err)))
	}
	return spec, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
