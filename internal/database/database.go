// Package database works with the tenants' databases in tursodb: it relays sync
// requests, applies the app's migrations, and copies the files for backups.
//
// All access goes through one Manager, whose lock per database is what makes a
// copy of the files consistent.
package database

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/pipeline"
	"github.com/fanboykun/turso-sync-gateway/internal/schema"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
	"github.com/fanboykun/turso-sync-gateway/internal/upstream"
)

var (
	// ErrUnavailable means tursodb cannot be reached or is overloaded.
	ErrUnavailable = errors.New("the database server is unavailable")
	// ErrFailed means tursodb answered with a server error.
	ErrFailed = errors.New("the database server could not handle the request")
	// ErrNotMigrated means a new database could not get the app's schema.
	ErrNotMigrated = errors.New("the database could not be set up")
)

// retryMigrationAfter is how long a database keeps its old schema after a
// migration failed, before the next try.
const retryMigrationAfter = 10 * time.Minute

type Manager struct {
	upstreams *upstream.Set
	schema    schema.Set
	timeout   time.Duration
	saved     func(context.Context, store.Tenant, int64) error
	log       *slog.Logger
	transport http.RoundTripper
	entries   sync.Map // database name to *entry
}

type entry struct {
	// data is held for reading by pulls, and for writing by everything that
	// changes the database or copies its files.
	data sync.RWMutex

	migrating sync.Mutex // guards the fields below
	migrated  bool
	usable    bool // it has some version of the schema
	retryAt   time.Time
}

// New returns a Manager. It calls saved when a tenant's database has reached a
// migration version.
func New(ups *upstream.Set, set schema.Set, timeout time.Duration, saved func(context.Context, store.Tenant, int64) error, log *slog.Logger) *Manager {
	return &Manager{
		upstreams: ups, schema: set, timeout: timeout, saved: saved, log: log,
		// Connect afresh for each request. tursodb closes every connection
		// after one response, and v0.8 serves one connection at a time, so an
		// idle one would block all tenants.
		transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true},
	}
}

func (m *Manager) entry(t store.Tenant) *entry {
	if e, ok := m.entries.Load(t.Database()); ok {
		return e.(*entry)
	}
	e, _ := m.entries.LoadOrStore(t.Database(), &entry{})
	return e.(*entry)
}

// Pull relays a client's request for changes.
func (m *Manager) Pull(ctx context.Context, t store.Tenant, header http.Header, body []byte) (*Response, error) {
	if err := m.Migrate(ctx, t); err != nil {
		return nil, err
	}
	e := m.entry(t)
	e.data.RLock()
	defer e.data.RUnlock()
	return m.send(ctx, t, "/pull-updates", header, body)
}

// Push relays a request made by pipeline.Prepare. It runs to its end even if
// the client disconnects, so that the lock covers all the time tursodb writes.
func (m *Manager) Push(ctx context.Context, t store.Tenant, header http.Header, body []byte) (*Response, error) {
	if err := m.Migrate(ctx, t); err != nil {
		return nil, err
	}
	e := m.entry(t)
	e.data.Lock()
	defer e.data.Unlock()
	return m.send(context.WithoutCancel(ctx), t, "/v2/pipeline", header, body)
}

// send returns once the whole response is read, so a slow client does not hold
// a tursodb connection.
func (m *Manager) send(ctx context.Context, t store.Tenant, path string, header http.Header, body []byte) (*Response, error) {
	log := m.log.With("tenant", t.Name, "upstream", t.Upstream)
	up, ok := m.upstreams.Get(t.Upstream)
	if !ok {
		log.Error("the tenant's upstream is not configured")
		return nil, ErrUnavailable
	}
	base, err := up.URL()
	if err != nil {
		return nil, ErrUnavailable
	}
	reqCtx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base.JoinPath("db", t.Database(), path).String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Only what tursodb needs. In particular, the token stays here.
	for _, name := range []string{"Content-Type", "X-Turso-Encryption-Key", "X-Turso-Encryption-Cipher"} {
		if values := header.Values(name); len(values) > 0 {
			req.Header[name] = values
		}
	}

	failed := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err() // the client has gone
		}
		log.Error("request to tursodb failed", "error", err)
		return ErrUnavailable
	}
	resp, err := m.transport.RoundTrip(req)
	if err != nil {
		return nil, failed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		// The detail can hold server paths, so it is logged and not returned.
		log.Error("tursodb returned an error", "path", path, "status", resp.StatusCode, "detail", string(detail))
		if resp.StatusCode == http.StatusServiceUnavailable {
			return nil, ErrUnavailable
		}
		return nil, ErrFailed
	}
	out := &Response{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type")}
	if err := out.fill(resp.Body); err != nil {
		out.Close()
		return nil, failed(err)
	}
	return out, nil
}

// Migrate brings a tenant's database to the newest migration, creating it if
// needed. It is cheap when there is nothing to do. If a migration fails, a
// database that already has a schema stays in use as it is and is tried again
// later, so the error is only logged.
func (m *Manager) Migrate(ctx context.Context, t store.Tenant) error {
	latest := m.schema.Latest()
	if t.MigratedTo >= latest {
		return nil
	}
	e := m.entry(t)
	e.migrating.Lock()
	defer e.migrating.Unlock()
	if e.migrated {
		return nil
	}
	if time.Now().After(e.retryAt) {
		applied, had, err := m.migrate(context.WithoutCancel(ctx), t, e)
		if errors.Is(err, ErrUnavailable) {
			return err
		}
		e.usable = had > 0 || t.MigratedTo > 0
		if err == nil {
			e.migrated = true
			if applied > 0 {
				m.log.Info("database migrated", "tenant", t.Name, "migrations", applied)
			}
			return m.saved(ctx, t, latest)
		}
		e.retryAt = time.Now().Add(retryMigrationAfter)
		m.log.Error("database not migrated", "tenant", t.Name, "retry_in", retryMigrationAfter, "error", err)
	}
	if !e.usable {
		return ErrNotMigrated
	}
	return nil
}

// Create makes the database of a tenant that is not stored yet and returns the
// version it is migrated to.
func (m *Manager) Create(ctx context.Context, t store.Tenant) (int64, error) {
	latest := m.schema.Latest()
	if latest == 0 {
		// Nothing to apply, but find out now whether tursodb can be used.
		_, err := m.script(ctx, t, pipeline.Statement{SQL: "SELECT 1"})
		return 0, err
	}
	_, _, err := m.migrate(ctx, t, m.entry(t))
	if err != nil && !errors.Is(err, ErrUnavailable) {
		m.log.Error("new database not set up", "tenant", t.Name, "error", err)
		return 0, ErrNotMigrated
	}
	return latest, err
}

// migrate returns how many migrations it applied and the version the database
// had before.
func (m *Manager) migrate(ctx context.Context, t store.Tenant, e *entry) (applied int, had int64, err error) {
	e.data.Lock()
	defer e.data.Unlock()

	table := `"` + m.schema.Table + `"`
	value, err := m.script(ctx, t,
		// The same table that Drizzle makes. Its SERIAL is not an alias for the
		// row ID in SQLite, so rows get their version as ID.
		pipeline.Statement{SQL: "CREATE TABLE IF NOT EXISTS " + table + " (id SERIAL PRIMARY KEY, hash text NOT NULL, created_at numeric)"},
		pipeline.Statement{SQL: "SELECT CAST(coalesce(max(created_at), 0) AS INTEGER) FROM " + table},
	)
	if err != nil {
		return 0, 0, err
	}
	if had, err = strconv.ParseInt(value, 10, 64); err != nil {
		return 0, 0, fmt.Errorf("read migration history: %w", err)
	}

	script := []pipeline.Statement{{SQL: "BEGIN IMMEDIATE"}}
	for _, mig := range m.schema.Migrations {
		if mig.Version <= had {
			continue
		}
		applied++
		for _, sql := range mig.Statements {
			script = append(script, pipeline.Statement{SQL: sql})
		}
		script = append(script, pipeline.Statement{
			SQL:  "INSERT INTO " + table + ` ("id", "hash", "created_at") VALUES (?, ?, ?)`,
			Args: []any{mig.Version, mig.Hash, mig.Version},
		})
	}
	if applied == 0 {
		return 0, had, nil
	}
	_, err = m.script(ctx, t, append(script, pipeline.Statement{SQL: "COMMIT"})...)
	return applied, had, err
}

func (m *Manager) script(ctx context.Context, t store.Tenant, statements ...pipeline.Statement) (string, error) {
	body, err := pipeline.Script(statements...)
	if err != nil {
		return "", err
	}
	resp, err := m.send(ctx, t, "/v2/pipeline", http.Header{"Content-Type": {"application/json"}}, body)
	if err != nil {
		return "", err
	}
	defer resp.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.Status != http.StatusOK {
		return "", fmt.Errorf("tursodb answered %d: %s", resp.Status, raw)
	}
	return pipeline.ScriptResult(raw)
}

// MigrateAll migrates the given tenants, waiting for tursodb to start, until
// all are done or ctx ends. One that fails does not stop the others.
func (m *Manager) MigrateAll(ctx context.Context, tenants []store.Tenant) {
	for {
		waiting := tenants[:0:0]
		for _, t := range tenants {
			if ctx.Err() != nil {
				return
			}
			if err := m.Migrate(ctx, t); errors.Is(err, ErrUnavailable) {
				waiting = append(waiting, t)
			}
		}
		if len(waiting) == 0 {
			return
		}
		tenants = waiting
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}
