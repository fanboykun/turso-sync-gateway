package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaults(t *testing.T) {
	dir := t.TempDir()
	c, err := parse(nil, dir)
	if err != nil {
		t.Fatal(err)
	}
	u := c.Upstreams[0]
	if u.Managed == nil || u.DataDir != filepath.Join(dir, "data", "upstreams", "local") || c.DefaultUpstream != "local" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestInvalid(t *testing.T) {
	for want, body := range map[string]string{
		"not found":                      "server: {lisen: ':1'}",
		"server.listen":                  "server: {listen: 'nope'}",
		"server.public_url":              "server: {public_url: 'app.example.com'}",
		"server.tls":                     "server: {tls: {cert_file: a}}",
		"server.cors_origins":            "server: {cors_origins: ['https://a.example/x']}",
		"netip":                          "server: {trusted_proxies: ['10.0.0.1']}",
		"not both":                       "admin: {token_env: A, token_file: b}",
		"exactly one of url and managed": "upstreams: [{name: a}]",
		"name: \"a\" is used twice":      "upstreams: [{name: a, managed: {}}, {name: a, managed: {}}]",
		"is used twice":                  "upstreams: [{name: a, data_dir: x, managed: {}}, {name: b, data_dir: x, managed: {}}]",
		"no upstream is named":           "default_upstream: z",
		"clients.sql":                    "clients: {sql: all}",
		"clients.labels":                 "clients: {labels: [A, A]}",
		"backup.timezone":                "backup: {timezone: Mars/Base}",
		"not a time such as":             "backup: {at: '25:00'}",
		"must match":                     "upstreams: [{name: '../x', managed: {}}]",
		"upstreams[0].url":               "upstreams: [{name: a, url: 'http://u:p@h'}]",
	} {
		if _, err := parse([]byte(body), t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parse(%s) = %v, want error containing %q", body, err, want)
		}
	}
}

func TestAdminTokenMustBeLong(t *testing.T) {
	t.Setenv("TSG_TEST_TOKEN", "short")
	c := &Config{Admin: Admin{TokenEnv: "TSG_TEST_TOKEN"}}
	if _, err := c.AdminToken(); err == nil {
		t.Fatal("short token accepted")
	}
	t.Setenv("TSG_TEST_TOKEN", strings.Repeat("x", 32))
	if got, err := c.AdminToken(); err != nil || len(got) != 32 {
		t.Fatal(got, err)
	}
}
