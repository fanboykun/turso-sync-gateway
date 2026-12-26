// Package store keeps tenants, clients and invites in SQLite.
//
// Tokens and invite codes are returned once, when created, and only their
// SHA-256 hashes are stored. They are random, so a fast hash is sufficient.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrInvalidInvite = errors.New("invite code is invalid, expired or used up")
	ErrTenantExists  = errors.New("a tenant with this name already exists")
	ErrUpstreamFull  = errors.New("upstream has reached max_databases")
	ErrLastOwner     = errors.New("cannot revoke the tenant's last owner")
)

// InputError reports a value the caller must correct.
type InputError struct{ msg string }

func (e *InputError) Error() string { return e.msg }

func inputError(format string, args ...any) error {
	return &InputError{fmt.Sprintf(format, args...)}
}

type Role string

const (
	RoleOwner  Role = "owner"  // sync, invite and manage clients
	RoleMember Role = "member" // sync
	RoleReader Role = "reader" // pull only
)

func (r Role) validate() error {
	switch r {
	case RoleOwner, RoleMember, RoleReader:
		return nil
	}
	return inputError("role must be owner, member or reader")
}

// Tenant owns one database. Its ID is also the database name in tursodb, so a
// reused tenant name can never reach an older tenant's data.
type Tenant struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Upstream  string    `json:"upstream"`
	Disabled  bool      `json:"disabled"`
	CreatedAt time.Time `json:"created_at"`
}

type Client struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	Name       string     `json:"name"`
	Role       Role       `json:"role"`
	CreatedAt  time.Time  `json:"created_at"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

type Invite struct {
	ID        string     `json:"id"`
	TenantID  string     `json:"tenant_id"`
	Role      Role       `json:"role"`
	MaxUses   int        `json:"max_uses"`
	Uses      int        `json:"uses"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

const schema = `
CREATE TABLE tenants (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	upstream   TEXT NOT NULL,
	disabled   INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE clients (
	id           TEXT PRIMARY KEY,
	tenant_id    TEXT NOT NULL REFERENCES tenants(id),
	name         TEXT NOT NULL,
	role         TEXT NOT NULL,
	token_hash   BLOB NOT NULL UNIQUE,
	created_at   INTEGER NOT NULL,
	last_seen_at INTEGER,
	revoked_at   INTEGER
) STRICT;
CREATE INDEX clients_tenant ON clients(tenant_id);
CREATE TABLE invites (
	id         TEXT PRIMARY KEY,
	tenant_id  TEXT NOT NULL REFERENCES tenants(id),
	role       TEXT NOT NULL,
	code_hash  BLOB NOT NULL UNIQUE,
	max_uses   INTEGER NOT NULL,
	uses       INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	revoked_at INTEGER
) STRICT;
CREATE INDEX invites_tenant ON invites(tenant_id);
PRAGMA user_version = 1;
`

const schemaVersion = 1

type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens the state file in dir, creating both if needed.
func Open(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openFile(filepath.Join(dir, "gateway.db"), 5*time.Second)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open state in %s: %w", dir, err)
	}
	return s, nil
}

func openFile(path string, busy time.Duration) (*sql.DB, error) {
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed // C:/x becomes file:///C:/x
	}
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {
		fmt.Sprintf("busy_timeout(%d)", busy.Milliseconds()), "journal_mode(WAL)", "foreign_keys(1)", "synchronous(FULL)",
	}}
	return sql.Open("sqlite", (&url.URL{Scheme: "file", Path: slashed, RawQuery: q.Encode()}).String())
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		switch version {
		case schemaVersion:
			return nil
		case 0:
			_, err := tx.ExecContext(ctx, schema)
			return err
		}
		return fmt.Errorf("state version %d was written by a newer gateway", version)
	})
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// LockInstance makes sure only one gateway serves dir. The lock is held by the
// operating system, so it disappears if the process dies. The CLI does not
// need it. Call release when done.
func LockInstance(ctx context.Context, dir string) (release func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openFile(filepath.Join(dir, "instance.lock"), 0)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		db.Close()
		return nil, fmt.Errorf("another gateway is already using %s: %w", dir, err)
	}
	return func() { db.Close() }, nil
}

var tenantName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// CreateTenant creates a tenant and its first owner, and returns the owner's token.
func (s *Store) CreateTenant(ctx context.Context, name, upstream string, maxOnUpstream int) (Tenant, Client, string, error) {
	if !tenantName.MatchString(name) {
		return Tenant{}, Client{}, "", inputError("tenant name must match %s", tenantName)
	}
	t := Tenant{ID: newID("t"), Name: name, Upstream: upstream, CreatedAt: s.timestamp()}
	var owner Client
	var token string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var sameName, onUpstream int
		err := tx.QueryRowContext(ctx,
			"SELECT count(*) FILTER (WHERE name = ?), count(*) FILTER (WHERE upstream = ?) FROM tenants",
			name, upstream).Scan(&sameName, &onUpstream)
		switch {
		case err != nil:
			return err
		case sameName > 0:
			return ErrTenantExists
		case onUpstream >= maxOnUpstream:
			return ErrUpstreamFull
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO tenants (id, name, upstream, created_at) VALUES (?, ?, ?, ?)",
			t.ID, t.Name, t.Upstream, t.CreatedAt.Unix()); err != nil {
			return err
		}
		owner, token, err = s.insertClient(ctx, tx, t.ID, "owner", RoleOwner)
		return err
	})
	if err != nil {
		return Tenant{}, Client{}, "", err
	}
	return t, owner, token, nil
}

const tenantColumns = "t.id, t.name, t.upstream, t.disabled, t.created_at"

func scanTenant(row scanner, more ...any) (Tenant, error) {
	var t Tenant
	var created int64
	err := row.Scan(append([]any{&t.ID, &t.Name, &t.Upstream, &t.Disabled, &created}, more...)...)
	t.CreatedAt = time.Unix(created, 0).UTC()
	return t, notFound(err)
}

func (s *Store) Tenant(ctx context.Context, name string) (Tenant, error) {
	return scanTenant(s.db.QueryRowContext(ctx, "SELECT "+tenantColumns+" FROM tenants t WHERE name = ?", name))
}

func (s *Store) Tenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+tenantColumns+" FROM tenants t ORDER BY name")
	return collect(rows, err, func(r scanner) (Tenant, error) { return scanTenant(r) })
}

func (s *Store) SetTenantDisabled(ctx context.Context, name string, disabled bool) error {
	return s.mustAffect(ctx, "UPDATE tenants SET disabled = ? WHERE name = ?", disabled, name)
}

// AddClient creates a client directly, without an invite.
func (s *Store) AddClient(ctx context.Context, tenantID, name string, role Role) (c Client, token string, err error) {
	if err := role.validate(); err != nil {
		return Client{}, "", err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		c, token, err = s.insertClient(ctx, tx, tenantID, name, role)
		return err
	})
	return c, token, err
}

func (s *Store) insertClient(ctx context.Context, tx *sql.Tx, tenantID, name string, role Role) (Client, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsFunc(name, unicode.IsControl) || !utf8.ValidString(name) {
		return Client{}, "", inputError("client name must be 1 to 100 printable characters")
	}
	token := newSecret("tsg_", 32)
	c := Client{ID: newID("c"), TenantID: tenantID, Name: name, Role: role, CreatedAt: s.timestamp()}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO clients (id, tenant_id, name, role, token_hash, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		c.ID, c.TenantID, c.Name, c.Role, hash(token), c.CreatedAt.Unix())
	return c, token, err
}

const clientColumns = "c.id, c.tenant_id, c.name, c.role, c.created_at, c.last_seen_at, c.revoked_at"

func clientFields(c *Client) (dest []any, finish func()) {
	var created int64
	var seen, revoked sql.NullInt64
	return []any{&c.ID, &c.TenantID, &c.Name, &c.Role, &created, &seen, &revoked}, func() {
		c.CreatedAt, c.LastSeenAt, c.RevokedAt = time.Unix(created, 0).UTC(), optionalTime(seen), optionalTime(revoked)
	}
}

// lastSeenInterval limits how often a busy client causes a write.
const lastSeenInterval = 5 * time.Minute

// Authenticate finds the active client that owns token. It returns ErrNotFound
// for an unknown or revoked token.
func (s *Store) Authenticate(ctx context.Context, token string) (Client, Tenant, error) {
	var c Client
	dest, finish := clientFields(&c)
	t, err := scanTenant(s.db.QueryRowContext(ctx,
		"SELECT "+tenantColumns+", "+clientColumns+` FROM clients c JOIN tenants t ON t.id = c.tenant_id
		 WHERE c.token_hash = ? AND c.revoked_at IS NULL`, hash(token)), dest...)
	if err != nil {
		return Client{}, Tenant{}, err
	}
	finish()
	if now := s.timestamp(); c.LastSeenAt == nil || now.Sub(*c.LastSeenAt) >= lastSeenInterval {
		// Best effort: a sync must not fail because this could not be recorded.
		_, _ = s.db.ExecContext(ctx, "UPDATE clients SET last_seen_at = ? WHERE id = ?", now.Unix(), c.ID)
	}
	return c, t, nil
}

func (s *Store) Clients(ctx context.Context, tenantID string) ([]Client, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+clientColumns+" FROM clients c WHERE tenant_id = ? ORDER BY created_at, id", tenantID)
	return collect(rows, err, func(r scanner) (Client, error) {
		var c Client
		dest, finish := clientFields(&c)
		err := r.Scan(dest...)
		finish()
		return c, err
	})
}

// RevokeClient ends a client's access. Unless force is set, it refuses to
// revoke the last owner, which would lock the tenant out.
func (s *Store) RevokeClient(ctx context.Context, tenantID, clientID string, force bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var role Role
		var otherOwners int
		err := tx.QueryRowContext(ctx, `SELECT role, (SELECT count(*) FROM clients
			WHERE tenant_id = c.tenant_id AND role = 'owner' AND revoked_at IS NULL AND id <> c.id)
			FROM clients c WHERE id = ? AND tenant_id = ? AND revoked_at IS NULL`, clientID, tenantID).Scan(&role, &otherOwners)
		if err != nil {
			return notFound(err)
		}
		if role == RoleOwner && otherOwners == 0 && !force {
			return ErrLastOwner
		}
		_, err = tx.ExecContext(ctx, "UPDATE clients SET revoked_at = ? WHERE id = ?", s.timestamp().Unix(), clientID)
		return err
	})
}

const (
	MaxInviteUses     = 1000
	MaxInviteLifetime = 30 * 24 * time.Hour
)

// CreateInvite returns the invite and its code.
func (s *Store) CreateInvite(ctx context.Context, tenantID string, role Role, maxUses int, lifetime time.Duration) (Invite, string, error) {
	if err := role.validate(); err != nil {
		return Invite{}, "", err
	}
	if maxUses < 1 || maxUses > MaxInviteUses {
		return Invite{}, "", inputError("max uses must be between 1 and %d", MaxInviteUses)
	}
	if lifetime < time.Minute || lifetime > MaxInviteLifetime {
		return Invite{}, "", inputError("invite lifetime must be between 1m and %s", MaxInviteLifetime)
	}
	code := newSecret("tsi_", 16)
	now := s.timestamp()
	inv := Invite{ID: newID("i"), TenantID: tenantID, Role: role, MaxUses: maxUses, CreatedAt: now, ExpiresAt: now.Add(lifetime)}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO invites (id, tenant_id, role, code_hash, max_uses, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		inv.ID, inv.TenantID, inv.Role, hash(code), inv.MaxUses, inv.CreatedAt.Unix(), inv.ExpiresAt.Unix())
	if err != nil {
		return Invite{}, "", err
	}
	return inv, code, nil
}

func (s *Store) Invites(ctx context.Context, tenantID string) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, tenant_id, role, max_uses, uses, created_at, expires_at, revoked_at
		FROM invites WHERE tenant_id = ? ORDER BY created_at, id`, tenantID)
	return collect(rows, err, func(r scanner) (Invite, error) {
		var i Invite
		var created, expires int64
		var revoked sql.NullInt64
		err := r.Scan(&i.ID, &i.TenantID, &i.Role, &i.MaxUses, &i.Uses, &created, &expires, &revoked)
		i.CreatedAt, i.ExpiresAt, i.RevokedAt = time.Unix(created, 0).UTC(), time.Unix(expires, 0).UTC(), optionalTime(revoked)
		return i, err
	})
}

func (s *Store) RevokeInvite(ctx context.Context, tenantID, inviteID string) error {
	return s.mustAffect(ctx, "UPDATE invites SET revoked_at = ? WHERE id = ? AND tenant_id = ? AND revoked_at IS NULL",
		s.timestamp().Unix(), inviteID, tenantID)
}

// Join exchanges an invite code for a new client. Every way a code can be
// unusable gives the same ErrInvalidInvite.
func (s *Store) Join(ctx context.Context, code, clientName string) (c Client, t Tenant, token string, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var inviteID string
		var role Role
		t, err = scanTenant(tx.QueryRowContext(ctx, "SELECT "+tenantColumns+`, i.id, i.role
			FROM invites i JOIN tenants t ON t.id = i.tenant_id
			WHERE i.code_hash = ? AND i.revoked_at IS NULL AND i.expires_at > ? AND i.uses < i.max_uses
			  AND t.disabled = 0`, hash(code), s.timestamp().Unix()), &inviteID, &role)
		if errors.Is(err, ErrNotFound) {
			return ErrInvalidInvite
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE invites SET uses = uses + 1 WHERE id = ?", inviteID); err != nil {
			return err
		}
		c, token, err = s.insertClient(ctx, tx, t.ID, clientName, role)
		return err
	})
	if err != nil {
		return Client{}, Tenant{}, "", err
	}
	return c, t, token, nil
}

type scanner interface{ Scan(...any) error }

func collect[T any](rows *sql.Rows, err error, scan func(scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{} // encodes as [] rather than null
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) mustAffect(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return ErrNotFound
}

// timestamp has the one-second precision that is stored.
func (s *Store) timestamp() time.Time { return s.now().UTC().Truncate(time.Second) }

func optionalTime(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.Unix(n.Int64, 0).UTC()
	return &t
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func hash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

func newSecret(prefix string, size int) string {
	b := make([]byte, size)
	rand.Read(b) // never fails; see crypto/rand
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func newID(prefix string) string {
	b := make([]byte, 12)
	rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}
