package main

import (
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
)

func TestInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my gateway")
	if err := run([]string{"init", "--dir", dir, "--listen", "127.0.0.1:9000", "--public-url", "https://sync.example.com"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(filepath.Join(dir, configFile))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "127.0.0.1:9000" || cfg.Server.PublicURL != "https://sync.example.com" {
		t.Errorf("%+v", cfg.Server)
	}
	// Everything stays in the folder.
	for _, path := range []string{cfg.StateDir, cfg.Backup.Dir, cfg.Admin.TokenFile, cfg.Upstreams[0].DataDir} {
		if !strings.HasPrefix(path, dir+string(filepath.Separator)) {
			t.Errorf("%s is outside %s", path, dir)
		}
	}
	token, err := cfg.AdminToken()
	if err != nil || len(token) != 64 {
		t.Fatal(token, err)
	}
	if info, err := os.Stat(cfg.Admin.TokenFile); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("token file: %v, %v", info.Mode(), err)
	}

	if err := run([]string{"init", "--dir", dir}, io.Discard); err == nil {
		t.Error("init replaced an existing config")
	}
	if again, _ := cfg.AdminToken(); again != token {
		t.Error("init replaced the token")
	}
}

func TestInitLeavesNothingAfterAnError(t *testing.T) {
	for _, args := range [][]string{{"--public-url", "nonsense"}, {"--listen", "nonsense"}, {"--listen", "a:1\n#"}} {
		dir := t.TempDir()
		if err := run(append([]string{"init", "--dir", dir}, args...), io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
		if left, _ := os.ReadDir(dir); len(left) > 0 {
			t.Errorf("%q left %v", args, left)
		}
	}
}

func TestSystemdFile(t *testing.T) {
	s := service{name: "app1", user: "me", program: "/opt/my app/turso-sync-gateway", config: "/opt/my app/gateway.yaml",
		writable: []string{"/opt/my app/data", "/opt/my app/data/upstreams/local", "/mnt/100%/backups"}}
	text, err := s.systemd()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"User=me",
		`ExecStart="/opt/my app/turso-sync-gateway" serve --config "/opt/my app/gateway.yaml"`,
		`ReadWritePaths="/opt/my app/data" "/mnt/100%%/backups"`,
	} {
		if !strings.Contains(text, line+"\n") {
			t.Errorf("no line %s in\n%s", line, text)
		}
	}
	s.program = `/opt/a"b`
	if _, err := s.systemd(); err == nil {
		t.Error("a path that breaks the file was accepted")
	}
}

func TestLaunchdFileIsValidXML(t *testing.T) {
	text := service{name: "a&b", user: "me", program: "/x/<y>", config: "/x/gateway.yaml"}.launchd()
	d := xml.NewDecoder(strings.NewReader(text))
	for {
		if _, err := d.Token(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatal(err)
		}
	}
}
