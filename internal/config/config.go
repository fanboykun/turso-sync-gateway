// Package config loads and validates the YAML file that describes one instance.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const minAdminTokenLength = 32

type Config struct {
	Server          Server     `yaml:"server"`
	Admin           Admin      `yaml:"admin"`
	StateDir        string     `yaml:"state_dir"`
	Limits          Limits     `yaml:"limits"`
	Log             Log        `yaml:"log"`
	DefaultUpstream string     `yaml:"default_upstream"`
	Upstreams       []Upstream `yaml:"upstreams"`
}

type Server struct {
	Listen         string         `yaml:"listen"`
	PublicURL      string         `yaml:"public_url"`
	TLS            TLS            `yaml:"tls"`
	TrustedProxies []netip.Prefix `yaml:"trusted_proxies"`
	CORSOrigins    []string       `yaml:"cors_origins"`
}

type TLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

type Admin struct {
	TokenEnv  string `yaml:"token_env"`
	TokenFile string `yaml:"token_file"`
}

type Limits struct {
	MaxRequestBytes      int64         `yaml:"max_request_bytes"`
	MaxRequestsPerTenant int           `yaml:"max_requests_per_tenant"`
	UpstreamTimeout      time.Duration `yaml:"upstream_timeout"`
}

type Log struct {
	Level  slog.Level `yaml:"level"`
	Format string     `yaml:"format"`
}

// Upstream is one tursodb sync server. Exactly one of URL and Managed is set
// after loading.
type Upstream struct {
	Name         string   `yaml:"name"`
	MaxDatabases int      `yaml:"max_databases"`
	URL          string   `yaml:"url"`
	Managed      *Managed `yaml:"managed"`
}

type Managed struct {
	Binary  string `yaml:"binary"`
	DataDir string `yaml:"data_dir"`
	Workers int    `yaml:"workers"`
}

// Load reads path, applies defaults, and makes relative paths relative to the
// config file, so the working directory does not matter.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	c, err := parse(raw, filepath.Dir(abs))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func parse(raw []byte, dir string) (*Config, error) {
	c := Config{
		Server:   Server{Listen: "127.0.0.1:8080"},
		StateDir: "data",
		Limits: Limits{
			MaxRequestBytes:      64 << 20,
			MaxRequestsPerTenant: 16,
			UpstreamTimeout:      2 * time.Minute,
		},
		Log: Log{Format: "text"},
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a misspelt setting must not be ignored silently
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	resolve := func(p *string) {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	resolve(&c.StateDir)
	resolve(&c.Server.TLS.CertFile)
	resolve(&c.Server.TLS.KeyFile)
	resolve(&c.Admin.TokenFile)

	if len(c.Upstreams) == 0 {
		c.Upstreams = []Upstream{{Name: "local", Managed: &Managed{}}}
	}
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		if u.MaxDatabases == 0 {
			u.MaxDatabases = 256
		}
		if m := u.Managed; m != nil {
			if m.DataDir == "" {
				m.DataDir = filepath.Join(c.StateDir, "upstreams", u.Name)
			}
			resolve(&m.DataDir)
			if strings.ContainsAny(m.Binary, `/\`) {
				resolve(&m.Binary)
			}
		}
	}
	if c.DefaultUpstream == "" {
		c.DefaultUpstream = c.Upstreams[0].Name
	}
	c.Server.PublicURL = strings.TrimRight(c.Server.PublicURL, "/")
	return &c, c.validate()
}

var upstreamName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func (c *Config) validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if _, _, err := net.SplitHostPort(c.Server.Listen); err != nil {
		fail("server.listen: %w", err)
	}
	if c.Server.PublicURL != "" && !isHTTPURL(c.Server.PublicURL) {
		fail("server.public_url: must be an http(s) URL without credentials, query or fragment")
	}
	if (c.Server.TLS.CertFile == "") != (c.Server.TLS.KeyFile == "") {
		fail("server.tls: set both cert_file and key_file, or neither")
	}
	for _, o := range c.Server.CORSOrigins {
		if u, err := url.Parse(o); o != "*" && (err != nil || !isHTTPURL(o) || u.Path != "") {
			fail("server.cors_origins: %q must be \"*\" or an origin such as https://app.example.com", o)
		}
	}
	if c.Admin.TokenEnv != "" && c.Admin.TokenFile != "" {
		fail("admin: set token_env or token_file, not both")
	}
	if c.Limits.MaxRequestBytes <= 0 || c.Limits.MaxRequestsPerTenant <= 0 || c.Limits.UpstreamTimeout <= 0 {
		fail("limits: values must be positive")
	}
	if c.Log.Format != "text" && c.Log.Format != "json" {
		fail("log.format: must be text or json")
	}

	names, dirs := map[string]bool{}, map[string]bool{}
	for i, u := range c.Upstreams {
		if !upstreamName.MatchString(u.Name) {
			fail("upstreams[%d].name: %q must match %s", i, u.Name, upstreamName)
		}
		if names[u.Name] {
			fail("upstreams[%d].name: %q is used twice", i, u.Name)
		}
		names[u.Name] = true
		if u.MaxDatabases < 0 {
			fail("upstreams[%d].max_databases: must be positive", i)
		}
		switch {
		case (u.URL == "") == (u.Managed == nil):
			fail("upstreams[%d]: set exactly one of url and managed", i)
		case u.Managed != nil:
			if u.Managed.Workers < 0 {
				fail("upstreams[%d].managed.workers: must not be negative", i)
			}
			if dirs[u.Managed.DataDir] {
				fail("upstreams[%d].managed.data_dir: %q is used twice", i, u.Managed.DataDir)
			}
			dirs[u.Managed.DataDir] = true
		case !isHTTPURL(u.URL):
			fail("upstreams[%d].url: must be an http(s) URL without credentials, query or fragment", i)
		}
	}
	if !names[c.DefaultUpstream] {
		fail("default_upstream: no upstream is named %q", c.DefaultUpstream)
	}
	return errors.Join(errs...)
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// AdminToken reads the admin token. It is empty if none is configured, which
// turns the admin API off.
func (c *Config) AdminToken() (string, error) {
	var token, source string
	switch {
	case c.Admin.TokenEnv != "":
		source = "environment variable " + c.Admin.TokenEnv
		token = os.Getenv(c.Admin.TokenEnv)
	case c.Admin.TokenFile != "":
		source = c.Admin.TokenFile
		raw, err := os.ReadFile(c.Admin.TokenFile)
		if err != nil {
			return "", fmt.Errorf("admin token: %w", err)
		}
		token = strings.TrimSpace(string(raw))
	default:
		return "", nil
	}
	if len(token) < minAdminTokenLength {
		return "", fmt.Errorf("admin token from %s must have at least %d characters", source, minAdminTokenLength)
	}
	return token, nil
}
