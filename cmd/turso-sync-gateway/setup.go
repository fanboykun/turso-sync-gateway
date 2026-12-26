package main

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
	"github.com/fanboykun/turso-sync-gateway/internal/upstream"
)

// An instance lives in one folder: the executables, the config, the admin
// token, and all data, because relative paths in the config start there.
const (
	configFile = "gateway.yaml"
	tokenFile  = "admin.token"
)

// programDir is the folder the executable is in.
func programDir() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", err
	}
	return filepath.Dir(self), nil
}

// defaultConfigPath prefers the config next to the executable over one in the
// working directory, so that running one instance's executable from another's
// folder cannot use the wrong one.
func defaultConfigPath() string {
	if dir, err := programDir(); err == nil {
		path := filepath.Join(dir, configFile)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return configFile
}

const configTemplate = `# Settings of this gateway. Relative paths start at this file's folder.
# All settings: docs/configuration.md. Restart the gateway after a change.

server:
  listen: %s
  %spublic_url: %s   # the address your app's devices use
  trusted_proxies: [127.0.0.0/8, "::1/128"]   # a proxy on this machine

admin:
  token_file: ` + tokenFile + `   # for your app's server

state_dir: data

backup:
  dir: backups
  at: "03:00"
  timezone: UTC   # e.g. Asia/Jakarta
  keep_days: 14

# Your app's SQL migrations, applied to every tenant's database.
# migrations_dir: migrations

# For an app without a server of its own: devices create tenants themselves.
# signup:
#   enabled: true
# clients:
#   sql: sync
`

func initCommand(args []string, out io.Writer) error {
	fset := flag.NewFlagSet("init", flag.ContinueOnError)
	dir := fset.String("dir", "", "`folder` to set up (default: the folder of this program)")
	listen := fset.String("listen", "127.0.0.1:8080", "`address` to listen on")
	publicURL := fset.String("public-url", "", "`URL` that devices will use, e.g. https://sync.example.com")
	if err := fset.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fset.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fset.Arg(0))
	}
	if *dir == "" {
		var err error
		if *dir, err = programDir(); err != nil {
			return err
		}
	}
	return initialize(*dir, *listen, *publicURL, out)
}

func initialize(dir, listen, publicURL string, out io.Writer) (err error) {
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return fmt.Errorf("--listen: %w", err)
	}
	if strings.ContainsAny(listen+publicURL, "\n\r#\"'") {
		return errors.New("--listen and --public-url must be plain addresses")
	}
	comment := ""
	if publicURL == "" {
		comment, publicURL = "# ", "https://sync.example.com"
	}
	configPath, tokenPath := filepath.Join(dir, configFile), filepath.Join(dir, tokenFile)
	for _, path := range []string{configPath, tokenPath} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s exists already; init never replaces anything", path)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	token := make([]byte, 32)
	rand.Read(token)
	if err := createFile(tokenPath, 0o600, hex.EncodeToString(token)+"\n"); err != nil {
		return err
	}
	if err := createFile(configPath, 0o644, fmt.Sprintf(configTemplate, listen, comment, publicURL)); err != nil {
		return errors.Join(err, os.Remove(tokenPath))
	}
	if _, err := config.Load(configPath); err != nil {
		return errors.Join(err, os.Remove(tokenPath), os.Remove(configPath))
	}
	fmt.Fprintf(out, "created %s\ncreated %s\n", configPath, tokenPath)
	if _, err := upstream.FindBinary(""); err != nil {
		fmt.Fprintf(out, "\nStill missing: %v\n", err)
	}
	return nil
}

func createFile(path string, mode os.FileMode, body string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(body)
	return errors.Join(err, f.Close())
}

type service struct {
	name     string
	user     string
	program  string
	config   string
	writable []string // folders the gateway writes to
}

// serviceFile prints a service definition for the system it runs on. It only
// prints, so that people can read what they install as root.
func serviceFile(cfg *config.Config, configPath, name, userName string, out io.Writer) error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if program, err = filepath.EvalSymlinks(program); err != nil {
		return err
	}
	if configPath, err = filepath.Abs(configPath); err != nil {
		return err
	}
	if userName == "" {
		current, err := user.Current()
		if err != nil {
			return err
		}
		if current.Uid == "0" {
			return errors.New("run this as the user that the service should run as, or name one with --user")
		}
		userName = current.Username
	}
	s := service{name: name, user: userName, program: program, config: configPath, writable: []string{cfg.StateDir}}
	for _, u := range cfg.Upstreams {
		if u.Managed != nil {
			s.writable = append(s.writable, u.DataDir)
		}
	}
	if cfg.Backup.Dir != "" {
		s.writable = append(s.writable, cfg.Backup.Dir)
	}
	switch runtime.GOOS {
	case "linux":
		// systemd refuses to start if one of them does not exist yet.
		for _, dir := range s.writable {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
		}
		text, err := s.systemd()
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, text)
		return err
	case "darwin":
		_, err := io.WriteString(out, s.launchd())
		return err
	}
	return fmt.Errorf("no service file for %s; see docs/installation.md", runtime.GOOS)
}

func (s service) systemd() (string, error) {
	quote := func(path string) (string, error) {
		if strings.ContainsAny(path, "\"\\$\n") {
			return "", fmt.Errorf("systemd cannot use the path %q; choose a folder with a simpler name", path)
		}
		return `"` + strings.ReplaceAll(path, "%", "%%") + `"`, nil
	}
	program, err := quote(s.program)
	if err != nil {
		return "", err
	}
	configPath, err := quote(s.config)
	if err != nil {
		return "", err
	}
	var writable []string
	for _, dir := range s.writable {
		inside := false
		for _, other := range s.writable {
			inside = inside || strings.HasPrefix(dir, other+string(filepath.Separator))
		}
		if q, err := quote(dir); err != nil {
			return "", err
		} else if !inside {
			writable = append(writable, q)
		}
	}
	return fmt.Sprintf(`[Unit]
Description=Turso sync gateway (%s)
After=network-online.target
Wants=network-online.target

[Service]
User=%s
ExecStart=%s serve --config %s
Restart=on-failure
RestartSec=2

# Signal only the gateway, which finishes requests and then stops tursodb.
KillMode=mixed
TimeoutStopSec=45

# It may write to these folders and nowhere else.
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%s
PrivateTmp=yes
PrivateDevices=yes
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
`, s.name, s.user, program, configPath, strings.Join(writable, " ")), nil
}

func (s service) launchd() string {
	esc := func(v string) string {
		var b strings.Builder
		xml.EscapeText(&b, []byte(v))
		return b.String()
	}
	logFile := filepath.Join(filepath.Dir(s.config), "gateway.log")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>UserName</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>serve</string>
    <string>--config</string>
    <string>%s</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ExitTimeOut</key><integer>45</integer>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, esc(s.name), esc(s.user), esc(s.program), esc(s.config), esc(logFile))
}

// serviceName is the folder's name unless one is given.
func serviceName(given, configPath string) (string, error) {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	name := cmp.Or(given, filepath.Base(filepath.Dir(abs)))
	if strings.ContainsAny(name, "\n\r%") {
		return "", fmt.Errorf("invalid service name %q", name)
	}
	return name, nil
}
