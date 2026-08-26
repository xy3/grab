package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// config holds the one secret this app has: the shared password's bcrypt
// hash. It lives at ~/.config/grab/config.json, mode 0600, written only by
// -set-password — never typed into a chat transcript, never in the repo.
type config struct {
	PasswordHash string `json:"password_hash"`
}

var errNoConfig = errors.New("no config file")

func configPath() string {
	if p := os.Getenv("GRAB_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "grab", "config.json")
}

func loadConfig() (*config, error) {
	path := configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errNoConfig
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var c config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.PasswordHash == "" {
		return nil, errNoConfig
	}
	return &c, nil
}

// saveConfig writes with 0600 from the start (via OpenFile), not chmod after
// the fact — a chmod-after leaves a window where the file is created with the
// process umask, which on a shared box need not be restrictive.
func saveConfig(c *config) error {
	path := configPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(raw)
	return err
}
