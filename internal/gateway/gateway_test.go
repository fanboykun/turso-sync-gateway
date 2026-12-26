package gateway

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
	"github.com/fanboykun/turso-sync-gateway/internal/database"
	"github.com/fanboykun/turso-sync-gateway/internal/schema"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
	"github.com/fanboykun/turso-sync-gateway/internal/upstream"
)

const adminToken = "admin-token-admin-token-admin-token"

const (
	guardIdle    = `{"type":"ok","response":{"type":"batch","result":{"step_results":[null],"step_errors":[null]}}}`
	idlePipeline = `{"baton":null,"base_url":null,"results":[{"type":"ok","response":{"type":"batch","result":{"step_results":[{"rows":[[{"type":"integer","value":"0"}]]}],"step_errors":[null]}}},` + guardIdle + `]}`
)

type fixture struct {
	t        *testing.T
	url      string
	store    *store.Store
	gateway  *Gateway
	upstream atomic.Pointer[http.HandlerFunc]
	logs     *logBuffer
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func setup(t *testing.T, change func(*config.Config)) *fixture {
	f := &fixture{t: t, logs: &logBuffer{}}
	f.respond(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, idlePipeline) })
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*f.upstream.Load())(w, r) }))
	t.Cleanup(fake.Close)

	cfg := &config.Config{
		Signup:          config.Signup{PerHour: 5},
		Limits:          config.Limits{MaxRequestBytes: 1 << 20, MaxRequestsPerTenant: 4, UpstreamTimeout: 5 * time.Second},
		DefaultUpstream: "fake",
		Upstreams:       []config.Upstream{{Name: "fake", URL: fake.URL, MaxDatabases: 10}},
	}
	if change != nil {
		change(cfg)
	}
	log := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ups, err := upstream.Start(cfg.Upstreams, "", log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ups.Stop)
	f.store, err = store.Open(t.Context(), t.TempDir(), cfg.Clients.Labels)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	dbs := database.New(ups, schema.Set{}, cfg.Limits.UpstreamTimeout, f.store.SetMigrated, log)
	f.gateway = New(Options{Config: cfg, AdminToken: adminToken, Store: f.store, Upstreams: ups, Databases: dbs, Log: log})
	srv := httptest.NewServer(f.gateway.Handler())
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fixture) respond(h http.HandlerFunc) { f.upstream.Store(&h) }

func (f *fixture) do(method, path, token, body string) (int, string, http.Header) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, string(raw), resp.Header
}

func (f *fixture) expect(want int, method, path, token, body string) string {
	f.t.Helper()
	got, text, _ := f.do(method, path, token, body)
	if got != want {
		f.t.Fatalf("%s %s = %d %s, want %d", method, path, got, text, want)
	}
	return text
}

func field(t *testing.T, body string, path ...string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	for _, p := range path {
		v = v.(map[string]any)[p]
	}
	s, _ := v.(string)
	return s
}

func (f *fixture) tenant(name string) (ownerToken string) {
	f.t.Helper()
	return field(f.t, f.expect(201, "POST", "/v1/admin/tenants", adminToken, `{"name":"`+name+`"}`), "owner", "token")
}

const selectOne = `{"requests":[{"type":"execute","stmt":{"sql":"SELECT 1"}}]}`

func TestJoinAndRoles(t *testing.T) {
	f := setup(t, func(c *config.Config) { c.Server.PublicURL = "https://app1-sync.example.com" })
	owner := f.tenant("acme")
	other := f.tenant("other")

	invite := f.expect(201, "POST", "/v1/tenants/acme/invites", owner, `{"role":"reader"}`)
	joined := f.expect(201, "POST", "/v1/join", "", `{"code":"`+field(t, invite, "code")+`","client_name":"phone"}`)
	reader := field(t, joined, "token")
	if got := field(t, joined, "sync_url"); got != "https://app1-sync.example.com/db/acme/1" {
		t.Errorf("sync_url = %q", got)
	}
	f.expect(403, "POST", "/v1/join", "", `{"code":"`+field(t, invite, "code")+`","client_name":"again"}`)

	f.expect(200, "POST", "/db/acme/1/pull-updates", reader, "")
	f.expect(403, "POST", "/db/acme/1/v2/pipeline", reader, selectOne)
	f.expect(200, "POST", "/db/acme/1/v2/pipeline", owner, selectOne)

	// Nobody but the tenant's owners and the admin manages it.
	for _, token := range []string{reader, other} {
		f.expect(403, "GET", "/v1/tenants/acme/clients", token, "")
		f.expect(403, "POST", "/v1/tenants/acme/invites", token, `{}`)
	}
	f.expect(403, "POST", "/db/acme/1/pull-updates", other, "")
	if a, b := f.expect(403, "POST", "/db/acme/1/pull-updates", other, ""), f.expect(403, "POST", "/db/missing/1/pull-updates", other, ""); a != b {
		t.Error("the answer reveals which tenants exist")
	}
	f.expect(401, "GET", "/v1/admin/tenants", owner, "")
	f.expect(200, "GET", "/v1/tenants/acme/clients", adminToken, "")
	f.expect(401, "POST", "/db/acme/1/pull-updates", adminToken, "") // the admin has no database

	f.expect(204, "DELETE", "/v1/tenants/acme/clients/"+field(t, joined, "client_id"), owner, "")
	f.expect(401, "POST", "/db/acme/1/pull-updates", reader, "")
	f.expect(200, "PATCH", "/v1/admin/tenants/acme", adminToken, `{"disabled":true}`)
	f.expect(403, "POST", "/db/acme/1/pull-updates", owner, "")

	for _, secret := range []string{owner, reader, adminToken, field(t, invite, "code")} {
		if strings.Contains(f.logs.String(), secret) {
			t.Error("a secret was logged")
		}
	}
}

func TestUnauthenticatedRequestsNeverReachUpstream(t *testing.T) {
	f := setup(t, nil)
	f.tenant("acme")
	f.respond(func(http.ResponseWriter, *http.Request) { t.Error("reached upstream") })
	for _, token := range []string{"", "junk", "tsg_junk"} {
		f.expect(401, "POST", "/db/acme/1/v2/pipeline", token, selectOne)
		f.expect(401, "POST", "/db/acme/1/pull-updates", token, "")
	}
}

func TestAdminIsOffWithoutToken(t *testing.T) {
	f := setup(t, nil)
	f.gateway.adminHash = nil
	f.expect(401, "GET", "/v1/admin/tenants", "", "")
	f.expect(401, "GET", "/v1/admin/tenants", adminToken, "")
}

func TestForwarding(t *testing.T) {
	f := setup(t, nil)
	owner := f.tenant("acme")
	tenant, err := f.store.Tenant(t.Context(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), (5<<20)/16) // spills to a file
	f.respond(func(w http.ResponseWriter, r *http.Request) {
		if want := "/db/" + tenant.Database() + "/pull-updates"; r.URL.Path != want || r.URL.RawQuery != "" {
			t.Errorf("upstream URL = %s, want %s", r.URL, want)
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("the token was forwarded")
		}
		if r.ContentLength != 5 {
			t.Errorf("Content-Length = %d", r.ContentLength)
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/protobuf")
		w.Write(big)
	})
	status, body, header := f.do("POST", "/db/acme/1/pull-updates?x=1", owner, "hello")
	if status != 200 || body != string(big) {
		t.Fatalf("status %d, %d bytes, want %d", status, len(body), len(big))
	}
	if header.Get("Access-Control-Allow-Origin") != "" || header.Get("Content-Type") != "application/protobuf" {
		t.Errorf("headers = %v", header)
	}
}

func TestUpstreamErrorsHideDetails(t *testing.T) {
	f := setup(t, nil)
	owner := f.tenant("acme")
	f.respond(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "open /srv/secret/path", 500) })
	if body := f.expect(502, "POST", "/db/acme/1/pull-updates", owner, ""); strings.Contains(body, "secret") {
		t.Error(body)
	}
	if !strings.Contains(f.logs.String(), "/srv/secret/path") {
		t.Error("the operator cannot see the detail")
	}
	f.respond(func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) })
	f.expect(503, "POST", "/db/acme/1/pull-updates", owner, "")
}

func TestPipelineRules(t *testing.T) {
	f := setup(t, nil)
	owner := f.tenant("acme")
	fired := strings.Replace(idlePipeline, `"step_results":[null]`, `"step_results":[{}]`, 1)
	f.respond(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, fired) })
	f.expect(409, "POST", "/db/acme/1/v2/pipeline", owner, `{"requests":[]}`)

	f.respond(func(http.ResponseWriter, *http.Request) { t.Error("reached upstream") })
	f.expect(403, "POST", "/db/acme/1/v2/pipeline", owner, `{"requests":[{"type":"execute","stmt":{"sql":"VACUUM INTO '/tmp/x'"}}]}`)
	f.expect(400, "POST", "/db/acme/1/v2/pipeline", owner, `{`)
	f.expect(413, "POST", "/db/acme/1/v2/pipeline", owner, strings.Repeat(" ", 2<<20))
}

func TestCORS(t *testing.T) {
	f := setup(t, func(c *config.Config) { c.Server.CORSOrigins = []string{"https://app.example.com"} })
	for origin, want := range map[string]string{"https://app.example.com": "https://app.example.com", "https://evil.example": ""} {
		req, _ := http.NewRequest("OPTIONS", f.url+"/db/acme/1/pull-updates", nil)
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("origin %s: allowed %q, want %q", origin, got, want)
		}
	}
}

func TestClientIP(t *testing.T) {
	g := &Gateway{cfg: &config.Config{Server: config.Server{ClientIPHeader: "X-Forwarded-For", TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}}}
	for _, tc := range []struct{ remote, forwarded, want string }{
		{"203.0.113.9:1", "1.2.3.4", "203.0.113.9"}, // not a trusted proxy
		{"10.0.0.1:1", "1.2.3.4", "1.2.3.4"},
		{"10.0.0.1:1", "6.6.6.6, 1.2.3.4, 10.0.0.2", "1.2.3.4"}, // the first is forged
		{"10.0.0.1:1", "", "10.0.0.1"},
		{"10.0.0.1:1", "junk", "10.0.0.1"},
		{"[::ffff:10.0.0.1]:1", "2001:db8::1", "2001:db8::1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		r.Header.Set("X-Forwarded-For", tc.forwarded)
		if got := g.clientIP(r).String(); got != tc.want {
			t.Errorf("%+v: got %s", tc, got)
		}
	}
}

func withLabels(c *config.Config) {
	c.Signup = config.Signup{Enabled: true, PerHour: 2}
	c.Clients.Labels = []string{"A", "B", "C"}
	c.Server.ClientIPHeader = "CF-Connecting-IP"
	c.Server.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
}

func (f *fixture) from(ip, method, path, token, body string) (int, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.url+path, strings.NewReader(body))
	req.Header.Set("CF-Connecting-IP", ip)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestSignupPairAndLeave(t *testing.T) {
	f := setup(t, withLabels)
	status, body := f.from("1.1.1.1", "POST", "/v1/signup", "", `{"client_name":"Phone","label":"B","used_labels":["A"]}`)
	if status != 201 || field(t, body, "label") != "B" || field(t, body, "role") != "owner" {
		t.Fatal(status, body)
	}
	owner, tenant := field(t, body, "token"), field(t, body, "tenant")

	invite := f.expect(201, "POST", "/v1/tenants/"+tenant+"/invites", owner, `{"short":true}`)
	code := field(t, invite, "code")
	if len(code) != 6 || !strings.Contains(invite, `"expires_in_seconds":600`) {
		t.Fatal(invite)
	}
	joined := f.expect(201, "POST", "/v1/join", "", `{"code":"`+code+`"}`)
	if field(t, joined, "label") != "C" {
		t.Fatal(joined)
	}
	member := field(t, joined, "token")
	if me := f.expect(200, "GET", "/v1/me", member, ""); field(t, me, "sync_path") != "/db/"+tenant+"/1" || strings.Contains(me, "token") {
		t.Fatal(me)
	}
	if list := f.expect(200, "GET", "/v1/tenants/"+tenant+"/clients", owner, ""); strings.Count(list, `"me":true`) != 1 || strings.Count(list, `"me":false`) != 1 {
		t.Fatal(list)
	}
	f.expect(204, "DELETE", "/v1/me", member, "")
	f.expect(401, "GET", "/v1/me", member, "")
	if body := f.expect(409, "DELETE", "/v1/me", owner, ""); !strings.Contains(body, "last_owner") {
		t.Fatal(body)
	}
	if strings.Contains(f.logs.String(), code) {
		t.Error("the code was logged")
	}
}

func TestServerCreatesClients(t *testing.T) {
	f := setup(t, nil)
	owner := f.tenant("acme")
	other := f.tenant("other")
	path := "/v1/tenants/acme/clients"
	made := f.expect(201, "POST", path, adminToken, `{"name":"Phone"}`)
	member := field(t, made, "token")
	f.expect(200, "POST", field(t, made, "sync_path")+"/v2/pipeline", member, selectOne)
	f.expect(201, "POST", path, owner, `{"name":"Kiosk","role":"reader"}`)
	for _, token := range []string{member, other} {
		f.expect(403, "POST", path, token, `{"name":"x"}`)
	}
	f.expect(401, "POST", path, "", `{"name":"x"}`)
	f.expect(400, "POST", path, adminToken, `{"name":"x","role":"admin"}`)
	f.expect(400, "POST", path, adminToken, `{}`)
	f.expect(404, "POST", "/v1/tenants/missing/clients", adminToken, `{"name":"x"}`)
}

func TestSignupIsOffByDefault(t *testing.T) {
	setup(t, nil).expect(404, "POST", "/v1/signup", "", `{}`)
}

func TestSignupLimits(t *testing.T) {
	f := setup(t, func(c *config.Config) { withLabels(c); c.Upstreams[0].MaxDatabases = 3 })
	for i, want := range []int{201, 201, 429} {
		if status, body := f.from("1.1.1.1", "POST", "/v1/signup", "", ""); status != want {
			t.Fatalf("signup %d: %d %s", i, status, body)
		}
	}
	// The same /64, so the same client.
	for i, want := range []int{201, 503, 429} {
		if status, body := f.from(fmt.Sprintf("2001:db8::%d", i+1), "POST", "/v1/signup", "", ""); status != want {
			t.Fatalf("IPv6 signup %d: %d %s", i, status, body)
		}
	}
}

func TestSignupWithoutDatabaseLeavesNoTenant(t *testing.T) {
	f := setup(t, withLabels)
	f.respond(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", 503) })
	f.expect(503, "POST", "/v1/signup", "", "")
	if tenants, err := f.store.Tenants(t.Context()); err != nil || len(tenants) != 0 {
		t.Fatal(tenants, err)
	}
}

func TestGuessingShortCodes(t *testing.T) {
	f := setup(t, withLabels)
	now := time.Now()
	for _, l := range []*limiter{f.gateway.joins, f.gateway.wrongGuesses} {
		l.now = func() time.Time { return now }
	}
	guess := func(ip string) int {
		status, _ := f.from(ip, "POST", "/v1/join", "", `{"code":"000000"}`)
		return status
	}
	for i := range 6 {
		if got, want := guess("9.9.9.9"), map[bool]int{true: 403, false: 429}[i < 5]; got != want {
			t.Fatalf("guess %d: %d, want %d", i, got, want)
		}
	}
	for i := range 95 {
		if got := guess(fmt.Sprintf("8.8.8.%d", i)); got != 403 {
			t.Fatalf("guess %d from another address: %d", i, got)
		}
	}
	if got := guess("6.6.6.6"); got != 429 {
		t.Fatalf("a new address after 100 wrong guesses: %d", got)
	}
	// Long codes cannot be guessed and are never limited.
	if status, _ := f.from("9.9.9.9", "POST", "/v1/join", "", `{"code":"tsi_x"}`); status != 403 {
		t.Fatal(status)
	}
	now = now.Add(store.MaxShortLifetime)
	if got := guess("6.6.6.6"); got != 403 {
		t.Fatalf("after the window: %d", got)
	}
}

func TestOldGenerationIsRefused(t *testing.T) {
	f := setup(t, nil)
	owner := f.tenant("acme")
	tenant, _ := f.store.Tenant(t.Context(), "acme")
	if err := f.store.NextGeneration(t.Context(), tenant); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/pull-updates", "/v2/pipeline"} {
		if body := f.expect(410, "POST", "/db/acme/1"+path, owner, selectOne); !strings.Contains(body, "database_replaced") {
			t.Fatal(body)
		}
	}
	f.expect(200, "POST", "/db/acme/2/pull-updates", owner, "")
	if me := f.expect(200, "GET", "/v1/me", owner, ""); field(t, me, "sync_path") != "/db/acme/2" {
		t.Fatal(me)
	}
}

func TestSyncOnlySQL(t *testing.T) {
	f := setup(t, func(c *config.Config) { c.Clients.SQL = config.SQLSync })
	owner := f.tenant("acme")
	f.expect(403, "POST", "/db/acme/1/v2/pipeline", owner, selectOne)
	f.expect(200, "POST", "/db/acme/1/v2/pipeline", owner, `{"requests":[{"type":"execute","stmt":{"sql":"DELETE FROM t WHERE id = ?"}}]}`)
}
