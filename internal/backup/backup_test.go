package backup

import (
	"archive/tar"
	"compress/gzip"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
	"github.com/fanboykun/turso-sync-gateway/internal/database"
	"github.com/fanboykun/turso-sync-gateway/internal/schema"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
	"github.com/fanboykun/turso-sync-gateway/internal/upstream"
)

func setup(t *testing.T) (r *Runner, tenant store.Tenant, dataDir string) {
	t.Helper()
	dataDir = t.TempDir()
	log := slog.New(slog.DiscardHandler)
	ups, err := upstream.Start([]config.Upstream{{Name: "u", URL: "http://127.0.0.1:1", DataDir: dataDir}}, "", log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ups.Stop)
	st, err := store.Open(t.Context(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tenant, _, _, err = st.CreateTenant(t.Context(), store.NewTenant{ID: store.NewTenantID(), Name: "a", Upstream: "u", MaxOnUpstream: 9, OwnerName: "o"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dataDir, tenant.Database())
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"data": "pages", "data-wal": "log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jakarta, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Backup{Dir: t.TempDir(), At: config.TimeOfDay{Hour: 3}, Location: jakarta, KeepDays: 14}
	r = New(cfg, st, database.New(ups, schema.Set{}, time.Second, st.SetMigrated, log), log)
	return r, tenant, dataDir
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestScheduleAndRetention(t *testing.T) {
	r, tenant, _ := setup(t)
	at := func(s string) {
		now, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		r.now = func() time.Time { return now }
	}
	at("2026-12-25T19:59:00Z") // 02:59 on the 26th in Jakarta
	if r.due() {
		t.Error("due before 03:00")
	}
	at("2026-12-25T20:00:00Z")
	if !r.due() {
		t.Error("not due at 03:00")
	}
	for _, d := range []string{"2026-12-12", "2026-12-13", "notes"} {
		if err := os.Mkdir(filepath.Join(r.cfg.Dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	res, err := r.Run(t.Context())
	if err != nil || res.Databases != 1 {
		t.Fatal(res, err)
	}
	for path, want := range map[string]bool{
		"2026-12-26/" + tenant.Database() + ".tar.gz": true, "2026-12-26/" + StateFile: true,
		"2026-12-12": false, "2026-12-13": true, "notes": true,
	} {
		if exists(filepath.Join(r.cfg.Dir, path)) != want {
			t.Errorf("%s exists = %v", path, !want)
		}
	}
	if r.due() {
		t.Error("due twice on one day")
	}
}

func TestRestore(t *testing.T) {
	r, tenant, dataDir := setup(t)
	res, err := r.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(res.Dir, tenant.Database()+".tar.gz")
	if err := database.Restore(archive, dataDir, "copy"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dataDir, "copy", "data-wal")); err != nil || string(got) != "log" {
		t.Fatal(string(got), err)
	}
	if err := database.Restore(archive, dataDir, "copy"); err == nil {
		t.Error("replaced an existing database")
	}
}

func TestRestoreRefusesOtherFiles(t *testing.T) {
	for _, names := range [][]string{{"../data"}, {"data", "/data"}, {"data", "x"}, {"data-wal"}, {`data\..\x`}, nil} {
		path := filepath.Join(t.TempDir(), "x.tar.gz")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		for _, name := range names {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600}); err != nil {
				t.Fatal(err)
			}
		}
		tw.Close()
		gz.Close()
		f.Close()
		dataDir := t.TempDir()
		if err := database.Restore(path, dataDir, "copy"); err == nil {
			t.Errorf("%q was restored", names)
		}
		if left, _ := os.ReadDir(dataDir); len(left) > 0 {
			t.Errorf("%q left %v behind", names, left)
		}
	}
}
