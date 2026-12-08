package lua

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// FuzzModules loads two hostile modules (the main one and one it may require) into an extension of a group, runs
// the main module, presses a key, and stops the extension. Budgets must stop whatever the modules do: the runtime
// never fails the process, and it always stops.
func FuzzModules(f *testing.F) {
	paths, _ := filepath.Glob("builtin/*.lua")
	for _, p := range paths {
		src, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(src), "return {}")
	}
	f.Add(`local m = require("lib") wisp.action("go", function() return m.f(30) end) wisp.bind("F2", "go")`,
		`local M = {} function M.f(n) if n < 2 then return n end return M.f(n-1) + M.f(n-2) end return M`)
	f.Add(`wisp.on("output", function(e) wisp.state.x = (wisp.state.x or "") .. string.rep("y", 1e6) end)
		wisp.timer(0, function() error(setmetatable({}, {__tostring = function() while true do end end})) end)
		wisp.bind("F2", "a") wisp.action("a", function() coroutine.wrap(function() string.find(string.rep("a", 1e5), ".-.-.-.-b") end)() end)`, "")
	f.Fuzz(func(t *testing.T, main, lib string) {
		cfg := Config{Name: "fuzz", Modules: []Module{{Name: "main", Source: main}, {Name: "lib", Source: lib}},
			Service: newFakeService("g", "a"), Authorizer: allowAll(), Group: "g", Keyboard: true,
			Budget: Budget{Memory: 8 << 20, Retained: 8 << 20},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
		x, err := New(cfg)
		if err != nil {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- x.Run(ctx) }()
		wait, stop := context.WithTimeout(ctx, 5*time.Second)
		_ = x.do(wait, func() {})
		_, _ = x.Key(wait, "F2", 0)
		stop()
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("the extension did not stop")
		}
	})
}
