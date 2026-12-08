package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// passCache remembers, per target, the key of each package's last passing run so unchanged packages can be skipped.
// Losing an update to a concurrent run only costs a rerun.
type passCache struct {
	path string
	Pass map[string]string `json:"pass"` // import path to cache key
}

func loadPassCache(target string) *passCache {
	c := &passCache{Pass: map[string]string{}}
	dir, err := os.UserCacheDir()
	if err != nil {
		return c
	}
	c.path = filepath.Join(dir, "wisp-remotetest", target+".json")
	if data, err := os.ReadFile(c.path); err == nil {
		_ = json.Unmarshal(data, c)
		if c.Pass == nil {
			c.Pass = map[string]string{}
		}
	}
	return c
}

func (c *passCache) passed(pkg, key string) bool { return c.Pass[pkg] == key }

func (c *passCache) record(pkg, key, status string) {
	if status == statusPass {
		c.Pass[pkg] = key
	} else {
		delete(c.Pass, pkg)
	}
}

// save writes the cache atomically; failures are ignored because the cache is only an optimization.
func (c *passCache) save() {
	if c.path == "" {
		return
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".tmp-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		os.Remove(tmp.Name())
	}
}
