// Command soak runs wisp's soak test (package soak) and the programs its sessions run.
//
//	soak run -dir DIR -a WISP_A -version-a V -b WISP_B -version-b V [-sessions N] [-duration D]
//	soak gen -mode steady|flood|exit [-rate N] [-lines N] [-code N] [-width N]
//	soak tui -id ID
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nmeilick/wisp/test/soak"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		os.Exit(run(os.Args[2:]))
	case "gen":
		fs := flag.NewFlagSet("gen", flag.ExitOnError)
		var c soak.GenConfig
		mode := fs.String("mode", "steady", "steady, flood, or exit")
		fs.IntVar(&c.Rate, "rate", 20, "lines a second")
		fs.IntVar(&c.Lines, "lines", 1000, "exit mode: lines before exiting")
		fs.IntVar(&c.Code, "code", 0, "exit mode: exit code")
		fs.IntVar(&c.Width, "width", 80, "lines stay shorter than this")
		_ = fs.Parse(os.Args[2:])
		c.Mode = soak.GenMode(*mode)
		os.Exit(soak.Gen(c))
	case "tui":
		fs := flag.NewFlagSet("tui", flag.ExitOnError)
		id := fs.String("id", "t", "the id the header shows")
		_ = fs.Parse(os.Args[2:])
		os.Exit(soak.TUI(*id))
	}
	usage()
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: soak run|gen|tui [flags]; soak run -h for the run's flags")
	os.Exit(2)
}

func run(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var c soak.Config
	fs.StringVar(&c.Dir, "dir", "", "run directory (must not exist or be empty)")
	fs.StringVar(&c.BinA, "a", "", "first wisp build")
	fs.StringVar(&c.BinB, "b", "", "second wisp build (same code, other version string)")
	fs.StringVar(&c.VersionA, "version-a", "soak-a", "version string of the first build")
	fs.StringVar(&c.VersionB, "version-b", "soak-b", "version string of the second build")
	fs.IntVar(&c.Sessions, "sessions", 60, "sessions at a time")
	fs.DurationVar(&c.Duration, "duration", 15*time.Minute, "length of the chaos phase")
	fs.DurationVar(&c.ChaosEvery, "chaos-every", 10*time.Second, "mean time between disruptions")
	fs.DurationVar(&c.UpgradeEvery, "upgrade-every", 3*time.Minute, "mean time between holder upgrades")
	fs.DurationVar(&c.Calm, "calm", 0, "last part of the chaos phase without manager kills")
	profile := fs.String("profile", "stress", "stress (many sessions, 10x rates, churn, and input, frequent chaos) "+
		"or normal (realistic load); explicit flags win")
	fs.Float64Var(&c.RateScale, "rate-scale", 1, "multiply generator output rates")
	fs.Float64Var(&c.ChurnScale, "churn-scale", 1, "make attach detaches and resumes this many times more frequent")
	fs.Float64Var(&c.InputScale, "input-scale", 1, "make inputs this many times more frequent")
	fs.IntVar(&c.Clients, "clients", 0, "spread requests and streams over this many daemon-token clients")
	fs.DurationVar(&c.Sample, "sample", 30*time.Second, "time between memory samples")
	_ = fs.Parse(args)
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch *profile {
	case "normal":
	case "stress":
		defaults := map[string]func(){
			"sessions":      func() { c.Sessions = 200 },
			"rate-scale":    func() { c.RateScale = 10 },
			"churn-scale":   func() { c.ChurnScale = 10 },
			"input-scale":   func() { c.InputScale = 10 },
			"chaos-every":   func() { c.ChaosEvery = 4 * time.Second },
			"upgrade-every": func() { c.UpgradeEvery = 90 * time.Second },
			"clients":       func() { c.Clients = 6 },
		}
		for name, apply := range defaults {
			if !set[name] {
				apply()
			}
		}
	default:
		fmt.Fprintln(os.Stderr, "soak run: -profile must be stress or normal")
		return 2
	}
	if c.Dir == "" || c.BinA == "" || c.BinB == "" {
		fmt.Fprintln(os.Stderr, "soak run: -dir, -a, and -b are required")
		return 2
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "soak:", err)
		return 1
	}
	c.Self = self
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sum, err := soak.Run(ctx, c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "soak:", err)
		return 1
	}
	fmt.Print(sum.Text())
	if sum.Violations > 0 {
		return 3
	}
	return 0
}
