package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// settings names the machines the tests run on. They come from the environment, else from the git-ignored .env file
// at the repository root, so no host or account is written into the repository.
type settings struct {
	linux             string // SSH destination of the Linux target, also the jump host of the VMs
	windows           string // SSH destination of the Windows VM, as seen from the Linux host: user@host[:port]
	windowsKnownHosts string // known_hosts file for the Windows VM; empty uses ssh's default
	macos             string // SSH destination of the macOS VM, as seen from the Linux host: user@host[:port]
	macosKnownHosts   string // known_hosts file for the macOS VM; empty uses ssh's default
	macosVM           string // command on the Linux host that takes status, start --bg, and stop; empty: always on
}

// loadSettings reads the settings from the environment, falling back to root/.env for variables the environment leaves
// unset or empty. A missing .env file is not an error.
func loadSettings(root string) (settings, error) {
	file, err := readDotEnv(filepath.Join(root, ".env"))
	if err != nil {
		return settings{}, err
	}
	get := func(key string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
		return file[key]
	}
	return settings{
		linux:             get("WISP_TEST_LINUX"),
		windows:           get("WISP_TEST_WINDOWS"),
		windowsKnownHosts: get("WISP_TEST_WINDOWS_KNOWN_HOSTS"),
		macos:             get("WISP_TEST_MACOS"),
		macosKnownHosts:   get("WISP_TEST_MACOS_KNOWN_HOSTS"),
		macosVM:           get("WISP_TEST_MACOS_VM"),
	}, nil
}

// readDotEnv parses KEY=VALUE lines. Blank lines and lines starting with # are skipped, an optional "export " prefix is
// dropped, and one pair of matching quotes around the value is removed. Nothing is expanded.
func readDotEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			line = rest
		}
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("%s:%d: want KEY=VALUE", path, n)
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		vals[key] = val
	}
	return vals, sc.Err()
}

// splitPort splits user@host:port into user@host and port; without a port it returns dest and "". A bare IPv6
// address (more than one colon, no brackets) has no port; use an ssh_config alias to give it one.
func splitPort(dest string) (host, port string) {
	at := strings.LastIndex(dest, "@")
	if strings.Count(dest[at+1:], ":") > 1 && !strings.Contains(dest, "[") {
		return dest, ""
	}
	i := strings.LastIndex(dest, ":")
	if i <= at {
		return dest, ""
	}
	if _, err := strconv.ParseUint(dest[i+1:], 10, 16); err != nil {
		return dest, ""
	}
	return dest[:i], dest[i+1:]
}
