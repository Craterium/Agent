// Package config loads the agent configuration: a TOML file, overridden by
// environment variables CRATERIUM_AGENT_<KEY> (e.g. CRATERIUM_AGENT_PANEL_URL).
// Secrets can come from a file: token_file / CRATERIUM_AGENT_TOKEN_FILE.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

type Config struct {
	// PanelURL is the panel's public URL, e.g. https://panel.example.com.
	PanelURL string `toml:"panel_url"`
	// Token is the node token shown when the node was added in the panel.
	Token     string `toml:"token"`
	TokenFile string `toml:"token_file"`
	// DataDir holds the servers (<data>/servers) and the agent's state (<data>/run).
	DataDir string `toml:"data_dir"`
	// KeepServersRunning: servers stay up when the agent stops (e.g. for an
	// update) and are reconnected when it starts again.
	KeepServersRunning bool `toml:"keep_servers_running"`
	// DockerSocket is the Docker Engine socket ("" = DOCKER_HOST or the default).
	DockerSocket string `toml:"docker_socket"`
	// DockerDataDir is DataDir as the Docker host sees it, when the agent runs
	// in a container and cannot detect it ("" = detect).
	DockerDataDir string `toml:"docker_data_dir"`
	Log           Log    `toml:"log"`
}

type Log struct {
	Level  string `toml:"level"`  // debug, info, warn, error
	Format string `toml:"format"` // text, json
}

func Defaults() Config {
	return Config{DataDir: "/var/lib/craterium-agent", KeepServersRunning: true, Log: Log{Level: "info", Format: "text"}}
}

// Load reads path (missing is fine when everything comes from the environment)
// and applies the environment.
func Load(path string) (Config, error) {
	c := Defaults()
	if path != "" {
		if _, err := toml.DecodeFile(path, &c); err != nil && !errors.Is(err, os.ErrNotExist) {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	env := func(k string, dst *string) {
		if v, ok := os.LookupEnv("CRATERIUM_AGENT_" + k); ok {
			*dst = v
		}
	}
	env("PANEL_URL", &c.PanelURL)
	env("TOKEN", &c.Token)
	env("TOKEN_FILE", &c.TokenFile)
	env("DATA_DIR", &c.DataDir)
	env("DOCKER_SOCKET", &c.DockerSocket)
	env("DOCKER_DATA_DIR", &c.DockerDataDir)
	env("LOG_LEVEL", &c.Log.Level)
	env("LOG_FORMAT", &c.Log.Format)
	if v, ok := os.LookupEnv("CRATERIUM_AGENT_KEEP_SERVERS_RUNNING"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("CRATERIUM_AGENT_KEEP_SERVERS_RUNNING: %w", err)
		}
		c.KeepServersRunning = b
	}
	if c.Token == "" && c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return c, fmt.Errorf("token_file: %w", err)
		}
		c.Token = strings.TrimSpace(string(b))
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	u, err := url.Parse(c.PanelURL)
	if c.PanelURL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("panel_url must be the panel's URL, e.g. https://panel.example.com")
	}
	if u.Scheme == "http" && !loopback(u.Hostname()) {
		// the node token and all server traffic would cross the network in clear text
		return errors.New("panel_url must use https (http only for a panel on this machine)")
	}
	if !strings.HasPrefix(c.Token, "crtn_") {
		return errors.New("token must be the node token from the panel (crtn_…); set token or token_file")
	}
	if !filepath.IsAbs(c.DataDir) {
		return errors.New("data_dir must be an absolute path")
	}
	if c.DockerDataDir != "" && !filepath.IsAbs(c.DockerDataDir) {
		return errors.New("docker_data_dir must be an absolute path")
	}
	return nil
}

func loopback(h string) bool {
	switch h {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}
