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
	Signup          Signup     `yaml:"signup"`
	Clients         Clients    `yaml:"clients"`
	MigrationsDir   string     `yaml:"migrations_dir"`
	Backup          Backup     `yaml:"backup"`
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
	ClientIPHeader string         `yaml:"client_ip_header"`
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

// Signup lets anyone create a tenant, for apps without a backend of their own.
type Signup struct {
	Enabled bool `yaml:"enabled"`
	PerHour int  `yaml:"per_hour"` // per client address
}

type Clients struct {
	// Labels are given to a tenant's clients, each at most once.
	Labels []string `yaml:"labels"`
	SQL    SQLMode  `yaml:"sql"`
}

// SQLMode is what clients may send.
type SQLMode string

const (
	SQLSafe SQLMode = "safe" // anything that stays within the tenant's database
	SQLSync SQLMode = "sync" // only what a sync client sends by itself
)

type Backup struct {
	Dir      string    `yaml:"dir"` // empty turns backups off
	At       TimeOfDay `yaml:"at"`
	Timezone string    `yaml:"timezone"`
	KeepDays int       `yaml:"keep_days"`

	Location *time.Location `yaml:"-"` // from Timezone
}

// TimeOfDay is written as "03:00".
type TimeOfDay struct{ Hour, Minute int }

func (t *TimeOfDay) UnmarshalText(text []byte) error {
	parsed, err := time.Parse("15:04", string(text))
	if err != nil {
		return fmt.Errorf("%q is not a time such as 03:00", text)
	}
	t.Hour, t.Minute = parsed.Hour(), parsed.Minute()
	return nil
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
	Name         string `yaml:"name"`
	MaxDatabases int    `yaml:"max_databases"`
	URL          string `yaml:"url"`
	// DataDir is the --sync-dir of an external server on this machine. It is
	// needed only for backups. After loading it is also set for a managed one.
	DataDir string   `yaml:"data_dir"`
	Managed *Managed `yaml:"managed"`
}

type Managed struct {
	Binary  string `yaml:"binary"`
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
		Server:   Server{Listen: "127.0.0.1:8080", ClientIPHeader: "X-Forwarded-For"},
		Signup:   Signup{PerHour: 5},
		Clients:  Clients{SQL: SQLSafe},
		Backup:   Backup{At: TimeOfDay{Hour: 3}, Timezone: "UTC", KeepDays: 14},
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
	resolve(&c.MigrationsDir)
	resolve(&c.Backup.Dir)

	if len(c.Upstreams) == 0 {
		c.Upstreams = []Upstream{{Name: "local", Managed: &Managed{}}}
	}
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		if u.MaxDatabases == 0 {
			u.MaxDatabases = 256
		}
		if m := u.Managed; m != nil {
			if u.DataDir == "" {
				u.DataDir = filepath.Join(c.StateDir, "upstreams", u.Name)
			}
			if strings.ContainsAny(m.Binary, `/\`) {
				resolve(&m.Binary)
			}
		}
		resolve(&u.DataDir)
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

	if c.Signup.PerHour <= 0 {
		fail("signup.per_hour: must be positive")
	}
	if c.Clients.SQL != SQLSafe && c.Clients.SQL != SQLSync {
		fail("clients.sql: must be safe or sync")
	}
	labels := map[string]bool{}
	for _, l := range c.Clients.Labels {
		if l == "" || len(l) > 32 || labels[l] {
			fail("clients.labels: %q must be unique and 1 to 32 bytes long", l)
		}
		labels[l] = true
	}
	var err error
	if c.Backup.Location, err = time.LoadLocation(c.Backup.Timezone); err != nil {
		fail("backup.timezone: %w", err)
	}
	if c.Backup.KeepDays <= 0 {
		fail("backup.keep_days: must be positive")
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
		if u.DataDir != "" && dirs[u.DataDir] {
			fail("upstreams[%d].data_dir: %q is used twice", i, u.DataDir)
		}
		dirs[u.DataDir] = true
		switch {
		case (u.URL == "") == (u.Managed == nil):
			fail("upstreams[%d]: set exactly one of url and managed", i)
		case u.Managed != nil:
			if u.Managed.Workers < 0 {
				fail("upstreams[%d].managed.workers: must not be negative", i)
			}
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
