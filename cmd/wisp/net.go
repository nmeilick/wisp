package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/cli"
	"github.com/nmeilick/wisp/netserve"
	"github.com/nmeilick/wisp/servenet"
	"github.com/nmeilick/wisp/service"
)

// setupNetwork gives the manager this binary starts on first use (service.Reexec) the browser login of 'wisp web'.
func setupNetwork(ctx context.Context, s *service.Service) func() {
	nw := servenet.New(ctx, s, "", slog.New(slog.NewTextHandler(os.Stderr, nil)))
	return nw.Wait
}

// listenNetwork opens the network listener of 'daemon run --listen' and adds the daemon token of --token-file.
func listenNetwork(ctx context.Context, s *service.Service, nw *servenet.Network, o cli.DaemonOptions) error {
	if o.Listen == "" {
		return nil
	}
	if o.TokenFile != "" {
		data, err := os.ReadFile(o.TokenFile)
		if err != nil {
			return fmt.Errorf("reading the token file: %w", err)
		}
		// Daemon tokens are kept across restarts: replace the file's token, so a rotated file revokes the old one.
		spec := api.TokenSpec{Label: "token-file", Role: api.RoleOwn, Secret: strings.TrimSpace(string(data))}
		if err := s.DeleteDaemonToken(ctx, spec.Label); err != nil && !errors.Is(err, api.CodeNoToken) {
			return fmt.Errorf("replacing the daemon token of %s: %w", o.TokenFile, err)
		}
		if _, err := s.AddDaemonToken(ctx, spec); err != nil {
			return fmt.Errorf("adding the daemon token of %s: %w", o.TokenFile, err)
		}
	}
	cfg := netserve.Config{Addr: o.Listen, CertFile: o.CertFile, KeyFile: o.KeyFile,
		Auth: netserve.Auth{BasicTokens: true, Disabled: o.NoAuth}}
	switch o.TLS {
	case "on":
		cfg.TLS = netserve.TLSOn
	case "off":
		cfg.TLS = netserve.TLSOff
	}
	_, err := nw.Listen(cfg)
	return err
}

// openURL opens a file or URL with the desktop's handler.
func openURL(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
