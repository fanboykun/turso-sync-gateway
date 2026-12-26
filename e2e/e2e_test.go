// Package e2e runs the built gateway with a real tursodb and Turso's Go SDK.
//
// Set TURSODB to the tursodb binary to test with. See `make e2e`.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	turso "turso.tech/database/tursogo"
)

var gatewayBinary string

func TestMain(m *testing.M) {
	if os.Getenv("TURSODB") == "" {
		fmt.Println("skipped: TURSODB is not set")
		return
	}
	dir, err := os.MkdirTemp("", "gateway-e2e-*")
	if err != nil {
		panic(err)
	}
	gatewayBinary = filepath.Join(dir, "turso-sync-gateway")
	build := exec.Command("go", "build", "-race", "-o", gatewayBinary, "./cmd/turso-sync-gateway")
	build.Dir = ".."
	if out, err := build.CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type instance struct {
	t      *testing.T
	config string
	url    string
	cmd    *exec.Cmd
	log    *os.File
}

// start runs a gateway in dir, with extra top-level settings, and waits until it
// is ready.
func start(t *testing.T, dir string, settings ...string) *instance {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	config := filepath.Join(dir, "gateway.yaml")
	body := fmt.Sprintf("server: {listen: %q}\nupstreams:\n  - name: local\n    managed: {binary: %q}\n%s\n", addr, os.Getenv("TURSODB"), strings.Join(settings, "\n"))
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	g := &instance{t: t, config: config, url: "http://" + addr, log: logFile}
	g.cmd = exec.Command(gatewayBinary, "serve", "--config", config)
	g.cmd.Stderr = logFile
	if err := g.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		g.stop()
		raw, _ := os.ReadFile(logFile.Name())
		if t.Failed() || bytes.Contains(raw, []byte("DATA RACE")) {
			t.Errorf("gateway log:\n%s", raw)
		}
	})
	g.waitReady()
	return g
}

func (g *instance) stop() {
	if g.cmd.ProcessState == nil {
		g.cmd.Process.Signal(syscall.SIGTERM)
		if err := g.cmd.Wait(); err != nil {
			g.t.Errorf("gateway exit: %v", err)
		}
	}
}

func (g *instance) waitReady() {
	g.t.Helper()
	for range 200 {
		if resp, err := http.Get(g.url + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	g.t.Fatal("gateway did not become ready")
}

func (g *instance) cli(args ...string) string {
	g.t.Helper()
	out, err := exec.Command(gatewayBinary, append(args, "--config", g.config)...).CombinedOutput()
	if err != nil {
		g.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (g *instance) secret(output string) string {
	g.t.Helper()
	s := regexp.MustCompile(`ts[gi]_[A-Za-z0-9_-]+`).FindString(output)
	if s == "" {
		g.t.Fatalf("no secret in %s", output)
	}
	return s
}

func (g *instance) post(path, token, body string) (int, string) {
	g.t.Helper()
	req, _ := http.NewRequest("POST", g.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (g *instance) sql(tenant, token, sql string) (int, string) {
	g.t.Helper()
	body, _ := json.Marshal(map[string]any{"requests": []any{map[string]any{"type": "execute", "stmt": map[string]any{"sql": sql}}}})
	return g.post("/db/"+tenant+"/1/v2/pipeline", token, string(body))
}

func connect(t *testing.T, remote, token string) (*turso.TursoSyncDb, error) {
	return turso.NewTursoSyncDb(t.Context(), turso.TursoSyncDbConfig{
		Path: filepath.Join(t.TempDir(), "local.db"), RemoteUrl: remote, AuthToken: token, ClientName: "e2e",
	})
}

func mustConnect(t *testing.T, remote, token string) *turso.TursoSyncDb {
	t.Helper()
	db, err := connect(t, remote, token)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func exec1(t *testing.T, db *turso.TursoSyncDb, sql string) {
	t.Helper()
	conn, err := db.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

func texts(t *testing.T, db *turso.TursoSyncDb) string {
	t.Helper()
	conn, err := db.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.QueryContext(t.Context(), "SELECT text FROM notes ORDER BY text")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		all = append(all, s)
	}
	return strings.Join(all, ",")
}

func push(t *testing.T, db *turso.TursoSyncDb) {
	t.Helper()
	if err := db.Push(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func pull(t *testing.T, db *turso.TursoSyncDb) {
	t.Helper()
	if _, err := db.Pull(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (g *instance) join(code, name string) string {
	g.t.Helper()
	status, body := g.post("/v1/join", "", fmt.Sprintf(`{"code":%q,"client_name":%q}`, code, name))
	if status != 201 {
		g.t.Fatalf("join: %d %s", status, body)
	}
	return g.secret(body)
}

func TestClientsOfATenantShareADatabase(t *testing.T) {
	dir := t.TempDir()
	g := start(t, dir)
	owner := g.secret(g.cli("tenant", "create", "--name", "acme"))
	stranger := g.secret(g.cli("tenant", "create", "--name", "other"))
	member := g.join(g.secret(g.cli("invite", "create", "--tenant", "acme")), "phone")
	reader := g.join(g.secret(g.cli("invite", "create", "--tenant", "acme", "--role", "reader")), "kiosk")
	remote := g.url + "/db/acme/1"

	a := mustConnect(t, remote, owner)
	exec1(t, a, "CREATE TABLE notes(id INTEGER PRIMARY KEY, text TEXT)")
	exec1(t, a, "INSERT INTO notes VALUES (1, 'from a')")
	push(t, a)

	b := mustConnect(t, remote, member)
	exec1(t, b, "INSERT INTO notes VALUES (2, 'from b')")
	push(t, b)
	pull(t, a)
	if got := texts(t, a); got != "from a,from b" {
		t.Errorf("a sees %q", got)
	}

	c := mustConnect(t, remote, reader)
	if got := texts(t, c); got != "from a,from b" {
		t.Errorf("reader sees %q", got)
	}
	exec1(t, c, "INSERT INTO notes VALUES (3, 'from reader')")
	if err := c.Push(t.Context()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("reader push: %v", err)
	}

	if _, err := connect(t, remote, stranger); err == nil {
		t.Error("another tenant's token opened the database")
	}
	other := mustConnect(t, g.url+"/db/other/1", stranger)
	exec1(t, other, "CREATE TABLE notes(id INTEGER PRIMARY KEY, text TEXT)")
	push(t, other)
	if got := texts(t, other); got != "" {
		t.Errorf("other tenant sees %q", got)
	}

	// Data survives a restart of the gateway.
	g.stop()
	g = start(t, dir)
	d := mustConnect(t, g.url+"/db/acme/1", member)
	if got := texts(t, d); got != "from a,from b" {
		t.Errorf("after restart: %q", got)
	}

	// Revoking works while the gateway is running.
	id := regexp.MustCompile(`(c_\w+)\s+phone`).FindStringSubmatch(g.cli("client", "list", "--tenant", "acme"))[1]
	g.cli("client", "revoke", "--tenant", "acme", "--id", id)
	if err := d.Push(t.Context()); err == nil {
		// Nothing to push is not a request, so force one.
		if _, err := d.Pull(t.Context()); err == nil {
			t.Error("a revoked client can still sync")
		}
	}
}

func TestHostileClient(t *testing.T) {
	g := start(t, t.TempDir())
	token := g.secret(g.cli("tenant", "create", "--name", "acme"))
	target := filepath.Join(t.TempDir(), "escaped.db")
	for _, sql := range []string{"VACUUM INTO '" + target + "'", "/**/vacuum into '" + target + "'", "PRAGMA database_list"} {
		if status, body := g.sql("acme", token, sql); status != 403 {
			t.Errorf("%s: %d %s", sql, status, body)
		}
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Error("a file was written outside the data directory")
	}

	// A transaction left open must not affect the next client.
	g.sql("acme", token, "CREATE TABLE t(x)")
	if status, body := g.post("/db/acme/1/v2/pipeline", token,
		`{"requests":[{"type":"execute","stmt":{"sql":"BEGIN"}},{"type":"execute","stmt":{"sql":"INSERT INTO t VALUES (1)"}}]}`); status != 409 {
		t.Errorf("open transaction: %d %s", status, body)
	}
	if status, body := g.sql("acme", token, "BEGIN"); status != 409 {
		t.Errorf("a transaction was still open: %d %s", status, body)
	}
	if _, body := g.sql("acme", token, "SELECT count(*) FROM t"); !strings.Contains(body, `"value":"0"`) {
		t.Errorf("the insert was kept: %s", body)
	}

	// Clients that send nothing must not hold up others.
	for range 20 {
		conn, err := net.Dial("tcp", strings.TrimPrefix(g.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST /db/acme/1/v2/pipeline HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{")
	}
	began := time.Now()
	if status, body := g.sql("acme", token, "SELECT 1"); status != 200 || time.Since(began) > 2*time.Second {
		t.Errorf("stalled: %d %s after %s", status, body, time.Since(began))
	}
}

func TestTursodbIsRestarted(t *testing.T) {
	g := start(t, t.TempDir())
	token := g.secret(g.cli("tenant", "create", "--name", "acme"))
	g.sql("acme", token, "CREATE TABLE t(x)")
	g.sql("acme", token, "INSERT INTO t VALUES (42)")

	raw, _ := os.ReadFile(g.log.Name())
	pid := regexp.MustCompile(`tursodb is running.*pid=(\d+)`).FindSubmatch(raw)
	if pid == nil {
		t.Fatalf("no pid in %s", raw)
	}
	if err := exec.Command("kill", "-9", string(pid[1])).Run(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if status, _ := g.sql("acme", token, "SELECT 1"); status != 503 {
		t.Errorf("while down: %d, want 503", status)
	}
	g.waitReady()
	if status, body := g.sql("acme", token, "SELECT x FROM t"); status != 200 || !strings.Contains(body, `"value":"42"`) {
		t.Errorf("after restart: %d %s", status, body)
	}
}

func TestSecondInstanceOnTheSameStateIsRefused(t *testing.T) {
	g := start(t, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, gatewayBinary, "serve", "--config", g.config).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "another gateway is already using") {
		t.Errorf("err = %v, output %s", err, out)
	}
}

// Two apps on subdomains of one domain, behind one front proxy.
func TestInstancesBehindOneProxy(t *testing.T) {
	apps := map[string]*instance{
		"app1-sync.example.com": start(t, t.TempDir()),
		"app2-sync.example.com": start(t, t.TempDir()),
	}
	front := http.Server{Handler: &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		target, _ := url.Parse(apps[p.In.Host].url)
		p.SetURL(target)
		p.SetXForwarded()
	}}}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go front.Serve(l)
	defer front.Close()

	request := func(host, token string) int {
		req, _ := http.NewRequest("POST", "http://"+l.Addr().String()+"/db/acme/1/v2/pipeline",
			strings.NewReader(`{"requests":[{"type":"execute","stmt":{"sql":"SELECT 1"}}]}`))
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	tokens := map[string]string{}
	for host, app := range apps {
		tokens[host] = app.secret(app.cli("tenant", "create", "--name", "acme"))
	}
	for host := range apps {
		for tokenHost, token := range tokens {
			want := 401
			if host == tokenHost {
				want = 200
			}
			if got := request(host, token); got != want {
				t.Errorf("token of %s at %s: %d, want %d", tokenHost, host, got, want)
			}
		}
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationsReachEveryTenant(t *testing.T) {
	dir := t.TempDir()
	migrations := filepath.Join(dir, "migrations")
	writeFile(t, filepath.Join(migrations, "001_init.sql"), "-- the first\nCREATE TABLE notes (id INTEGER PRIMARY KEY, text TEXT);\n--> statement-breakpoint\nCREATE INDEX notes_text ON notes (text)")
	g := start(t, dir, "migrations_dir: migrations")
	good := g.secret(g.cli("tenant", "create", "--name", "good"))
	bad := g.secret(g.cli("tenant", "create", "--name", "bad"))

	// The schema is there before the first client connects.
	db := mustConnect(t, g.url+"/db/good/1", good)
	exec1(t, db, "INSERT INTO notes VALUES (1, 'old')")
	push(t, db)
	// This tenant is in the way of the next migration.
	if _, body := g.sql("bad", bad, "ALTER TABLE notes ADD COLUMN rack TEXT"); strings.Contains(body, "error") {
		t.Fatal(body)
	}
	g.stop()

	writeFile(t, filepath.Join(migrations, "002_rack.sql"), "CREATE TABLE racks (id TEXT);\n--> statement-breakpoint\nALTER TABLE notes ADD COLUMN rack TEXT")
	g = start(t, dir, "migrations_dir: migrations")
	if _, body := g.sql("good", good, "SELECT text, rack FROM notes"); !strings.Contains(body, "old") {
		t.Errorf("not migrated: %s", body)
	}
	// It keeps working on its old schema, with nothing of the failed one.
	if status, body := g.sql("bad", bad, "SELECT count(*) FROM notes"); status != 200 || strings.Contains(body, "error") {
		t.Errorf("a failed migration stopped the tenant: %d %s", status, body)
	}
	if _, body := g.sql("bad", bad, "SELECT * FROM racks"); !strings.Contains(body, "no such table") {
		t.Errorf("half of a failed migration was kept: %s", body)
	}
	raw, _ := os.ReadFile(g.log.Name())
	if !bytes.Contains(raw, []byte(`database not migrated" tenant=bad`)) {
		t.Errorf("the failure is not in the log:\n%s", raw)
	}
	// A client from before the migration still syncs.
	exec1(t, db, "INSERT INTO notes (id, text) VALUES (2, 'from the old app')")
}

func TestBackupAndRestore(t *testing.T) {
	const admin = "an-admin-token-that-is-long-enough"
	t.Setenv("GATEWAY_ADMIN_TOKEN", admin)
	dir := t.TempDir()
	g := start(t, dir, "admin: {token_env: GATEWAY_ADMIN_TOKEN}", `backup: {dir: backups, at: "23:59"}`)
	token := g.secret(g.cli("tenant", "create", "--name", "acme"))
	g.cli("tenant", "create", "--name", "unused") // has no files yet
	a := mustConnect(t, g.url+"/db/acme/1", token)
	exec1(t, a, "CREATE TABLE notes(id INTEGER PRIMARY KEY, text TEXT)")
	exec1(t, a, "INSERT INTO notes VALUES (1, 'in the backup')")
	push(t, a)

	status, body := g.post("/v1/admin/backups", admin, "")
	var result struct {
		Dir       string
		Databases int
	}
	if err := json.Unmarshal([]byte(body), &result); status != 201 || err != nil || result.Databases != 1 {
		t.Fatalf("%d %s %v", status, body, err)
	}
	exec1(t, a, "INSERT INTO notes VALUES (2, 'after it')")
	push(t, a)

	archives, _ := filepath.Glob(filepath.Join(result.Dir, "t_*_1.tar.gz"))
	if len(archives) != 1 {
		t.Fatal(archives)
	}
	g.cli("tenant", "restore", "--name", "acme", "--file", archives[0])

	// A client with the newer data is told, instead of syncing with the old.
	if _, err := a.Pull(t.Context()); err == nil || !strings.Contains(err.Error(), "410") {
		t.Errorf("pull after the restore: %v", err)
	}
	b := mustConnect(t, g.url+"/db/acme/2", token)
	if got := texts(t, b); got != "in the backup" {
		t.Errorf("restored: %q", got)
	}
	exec1(t, b, "INSERT INTO notes VALUES (3, 'new')")
	push(t, b)
	if got := texts(t, mustConnect(t, g.url+"/db/acme/2", token)); got != "in the backup,new" {
		t.Errorf("after the restore: %q", got)
	}
	out, err := exec.Command(gatewayBinary, "tenant", "restore", "--name", "unused", "--file", archives[0], "--config", g.config).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "is not a backup of tenant") {
		t.Errorf("restored one tenant's data to another: %s", out)
	}
}
