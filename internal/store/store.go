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
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	ErrCapacity      = errors.New("no room for another tenant")
	ErrLastOwner     = errors.New("cannot remove the tenant's last owner")
	ErrNoLabels      = errors.New("the tenant has used all client labels")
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

// Tenant owns one database, which is named after its ID, so a reused tenant
// name can never reach an older tenant's data.
type Tenant struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Upstream string `json:"upstream"`
	Disabled bool   `json:"disabled"`
	// Generation counts how often the database was replaced by a backup. A
	// client that is ahead of a restored database would be told "no changes"
	// for ever, so clients of an older generation are refused instead.
	Generation int64 `json:"generation"`
	// MigratedTo is the version of the newest migration known to be applied.
	MigratedTo int64     `json:"-"`
	CreatedAt  time.Time `json:"created_at"`
}

// Database is the name of the tenant's current database in tursodb.
func (t Tenant) Database() string { return fmt.Sprintf("%s_%d", t.ID, t.Generation) }

type Client struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	Name       string     `json:"name"`
	Role       Role       `json:"role"`
	Label      string     `json:"label,omitzero"` // only if labels are configured
	Pushed     bool       `json:"-"`              // has sent data, so its label is used for good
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
	disabled    INTEGER NOT NULL DEFAULT 0,
	generation  INTEGER NOT NULL DEFAULT 1,
	migrated_to INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
) STRICT;
CREATE TABLE clients (
	id           TEXT PRIMARY KEY,
	tenant_id    TEXT NOT NULL REFERENCES tenants(id),
	name         TEXT NOT NULL,
	role         TEXT NOT NULL,
	label        TEXT,
	pushed       INTEGER NOT NULL DEFAULT 0,
	token_hash   BLOB NOT NULL UNIQUE,
	created_at   INTEGER NOT NULL,
	last_seen_at INTEGER,
	revoked_at   INTEGER
) STRICT;
CREATE INDEX clients_tenant ON clients(tenant_id);
-- Labels a tenant has used, by clients or before it came here. See Store.labels.
CREATE TABLE labels (
	tenant_id TEXT NOT NULL REFERENCES tenants(id),
	label     TEXT NOT NULL,
	PRIMARY KEY (tenant_id, label)
) STRICT;
CREATE TABLE invites (
	id         TEXT PRIMARY KEY,
	tenant_id  TEXT NOT NULL REFERENCES tenants(id),
	role       TEXT NOT NULL,
	short      INTEGER NOT NULL,
	code_hash  BLOB UNIQUE, -- NULL once a short code is spent, so it can be drawn again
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
	// labels are given to clients in this order, each at most once per tenant,
	// for apps that print or number things per device. Empty turns them off.
	labels []string
}

// Open opens the state file in dir, creating both if needed.
func Open(ctx context.Context, dir string, labels []string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openFile(filepath.Join(dir, "gateway.db"), 5*time.Second)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, now: time.Now, labels: labels}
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

// NewTenant describes a tenant to create.
type NewTenant struct {
	ID            string // from NewTenantID
	Name          string
	Upstream      string
	MaxOnUpstream int
	MigratedTo    int64

	OwnerName string
	// OwnerLabel is the label the owner already uses, if any, and UsedLabels
	// those that no other client may get.
	OwnerLabel string
	UsedLabels []string
}

// NewTenantID returns an ID for a tenant that does not exist yet. It is also a
// valid tenant name.
func NewTenantID() string { return newID("t") }

// CreateTenant creates a tenant and its first owner, and returns the owner's token.
func (s *Store) CreateTenant(ctx context.Context, n NewTenant) (Tenant, Client, string, error) {
	fail := func(err error) (Tenant, Client, string, error) { return Tenant{}, Client{}, "", err }
	if !tenantName.MatchString(n.Name) {
		return fail(inputError("tenant name must match %s", tenantName))
	}
	for _, l := range append(slices.Clone(n.UsedLabels), n.OwnerLabel) {
		if l != "" && !slices.Contains(s.labels, l) {
			return fail(inputError("%q is not a configured client label", l))
		}
	}
	t := Tenant{ID: n.ID, Name: n.Name, Upstream: n.Upstream, Generation: 1, MigratedTo: n.MigratedTo, CreatedAt: s.timestamp()}
	var owner Client
	var token string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := s.checkRoom(ctx, tx, n); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO tenants (id, name, upstream, migrated_to, created_at) VALUES (?, ?, ?, ?, ?)",
			t.ID, t.Name, t.Upstream, t.MigratedTo, t.CreatedAt.Unix()); err != nil {
			return err
		}
		for _, l := range n.UsedLabels {
			if err := useLabel(ctx, tx, t.ID, l); err != nil {
				return err
			}
		}
		var err error
		owner, token, err = s.insertClient(ctx, tx, t.ID, n.OwnerName, RoleOwner, n.OwnerLabel)
		return err
	})
	if err != nil {
		return fail(err)
	}
	return t, owner, token, nil
}

// CheckRoom tells whether CreateTenant would refuse n, before its database is made.
func (s *Store) CheckRoom(ctx context.Context, n NewTenant) error {
	return s.checkRoom(ctx, s.db, n)
}

func (s *Store) checkRoom(ctx context.Context, q querier, n NewTenant) error {
	var sameName, onUpstream int
	err := q.QueryRowContext(ctx,
		"SELECT count(*) FILTER (WHERE name = ?), count(*) FILTER (WHERE upstream = ?) FROM tenants",
		n.Name, n.Upstream).Scan(&sameName, &onUpstream)
	switch {
	case err != nil:
		return err
	case sameName > 0:
		return ErrTenantExists
	case onUpstream >= n.MaxOnUpstream:
		return ErrCapacity
	}
	return nil
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func useLabel(ctx context.Context, tx *sql.Tx, tenantID, label string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO labels (tenant_id, label) VALUES (?, ?) ON CONFLICT DO NOTHING", tenantID, label)
	return err
}

func (s *Store) freeLabel(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT label FROM labels WHERE tenant_id = ?", tenantID)
	used, err := collect(rows, err, func(r scanner) (l string, err error) { return l, r.Scan(&l) })
	if err != nil {
		return "", err
	}
	for _, l := range s.labels {
		if !slices.Contains(used, l) {
			return l, nil
		}
	}
	return "", ErrNoLabels
}

const tenantColumns = "t.id, t.name, t.upstream, t.disabled, t.generation, t.migrated_to, t.created_at"

func scanTenant(row scanner, more ...any) (Tenant, error) {
	var t Tenant
	var created int64
	err := row.Scan(append([]any{&t.ID, &t.Name, &t.Upstream, &t.Disabled, &t.Generation, &t.MigratedTo, &created}, more...)...)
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

// SetMigrated records that a tenant's current database has every migration up
// to version.
func (s *Store) SetMigrated(ctx context.Context, t Tenant, version int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE tenants SET migrated_to = ? WHERE id = ? AND generation = ?", version, t.ID, t.Generation)
	return err
}

// NextGeneration points a tenant at the database that replaces its current one.
func (s *Store) NextGeneration(ctx context.Context, t Tenant) error {
	return s.mustAffect(ctx, "UPDATE tenants SET generation = generation + 1, migrated_to = 0 WHERE id = ? AND generation = ?", t.ID, t.Generation)
}

// AddClient creates a client directly, without an invite.
func (s *Store) AddClient(ctx context.Context, tenantID, name string, role Role) (c Client, token string, err error) {
	if err := role.validate(); err != nil {
		return Client{}, "", err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		c, token, err = s.insertClient(ctx, tx, tenantID, name, role, "")
		return err
	})
	return c, token, err
}

func (s *Store) insertClient(ctx context.Context, tx *sql.Tx, tenantID, name string, role Role, label string) (Client, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsFunc(name, unicode.IsControl) || !utf8.ValidString(name) {
		return Client{}, "", inputError("client name must be 1 to 100 printable characters")
	}
	if len(s.labels) > 0 {
		if label == "" {
			var err error
			if label, err = s.freeLabel(ctx, tx, tenantID); err != nil {
				return Client{}, "", err
			}
		}
		if err := useLabel(ctx, tx, tenantID, label); err != nil {
			return Client{}, "", err
		}
	}
	token := newSecret("tsg_", 32)
	c := Client{ID: newID("c"), TenantID: tenantID, Name: name, Role: role, Label: label, CreatedAt: s.timestamp()}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO clients (id, tenant_id, name, role, label, token_hash, created_at) VALUES (?, ?, ?, ?, nullif(?, ''), ?, ?)",
		c.ID, c.TenantID, c.Name, c.Role, c.Label, hash(token), c.CreatedAt.Unix())
	return c, token, err
}

const clientColumns = "c.id, c.tenant_id, c.name, c.role, coalesce(c.label, ''), c.pushed, c.created_at, c.last_seen_at, c.revoked_at"

func clientFields(c *Client) (dest []any, finish func()) {
	var created int64
	var seen, revoked sql.NullInt64
	return []any{&c.ID, &c.TenantID, &c.Name, &c.Role, &c.Label, &c.Pushed, &created, &seen, &revoked}, func() {
		c.CreatedAt, c.LastSeenAt, c.RevokedAt = time.Unix(created, 0).UTC(), optionalTime(seen), optionalTime(revoked)
	}
}

// lastSeenInterval limits how often a busy client causes a write.
const lastSeenInterval = time.Minute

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

// MarkPushed records that a client sends data. Call it before its first push.
func (s *Store) MarkPushed(ctx context.Context, clientID string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE clients SET pushed = 1 WHERE id = ?", clientID)
	return err
}

// Clients lists a tenant's clients, including revoked ones.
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
// revoke the last owner, which would lock the tenant out. The label of a client
// that never sent anything becomes free again.
func (s *Store) RevokeClient(ctx context.Context, tenantID, clientID string, force bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var role Role
		var label string
		var pushed bool
		var otherOwners int
		err := tx.QueryRowContext(ctx, `SELECT role, coalesce(label, ''), pushed, (SELECT count(*) FROM clients
			WHERE tenant_id = c.tenant_id AND role = 'owner' AND revoked_at IS NULL AND id <> c.id)
			FROM clients c WHERE id = ? AND tenant_id = ? AND revoked_at IS NULL`, clientID, tenantID).Scan(&role, &label, &pushed, &otherOwners)
		if err != nil {
			return notFound(err)
		}
		if role == RoleOwner && otherOwners == 0 && !force {
			return ErrLastOwner
		}
		// An owner's label can be in use from before the tenant was created.
		if !pushed && role != RoleOwner {
			if _, err := tx.ExecContext(ctx, "DELETE FROM labels WHERE tenant_id = ? AND label = ?", tenantID, label); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE clients SET revoked_at = ? WHERE id = ?", s.timestamp().Unix(), clientID)
		return err
	})
}

const (
	MaxInviteUses     = 1000
	MaxInviteLifetime = 30 * 24 * time.Hour
	// Short codes can be guessed, so they work briefly and once, and the
	// gateway limits attempts.
	MaxShortLifetime = 10 * time.Minute
)

// longCodePrefix tells long codes from short ones, which are 6 digits.
const longCodePrefix = "tsi_"

// IsLongCode tells whether code is of the kind that cannot be guessed.
func IsLongCode(code string) bool { return strings.HasPrefix(code, longCodePrefix) }

// NewInvite describes an invite. Zero values mean a member, one use, and 24
// hours or, for a short code, 10 minutes.
type NewInvite struct {
	Role     Role
	MaxUses  int
	Lifetime time.Duration
	Short    bool // 6 digits, to be typed by hand
}

// CreateInvite returns the invite and its code. A new short code ends the
// tenant's previous one.
func (s *Store) CreateInvite(ctx context.Context, tenantID string, n NewInvite) (Invite, string, error) {
	maxLifetime, maxUses := MaxInviteLifetime, MaxInviteUses
	if n.Short {
		maxLifetime, maxUses = MaxShortLifetime, 1
	}
	if n.Role == "" {
		n.Role = RoleMember
	}
	if n.MaxUses == 0 {
		n.MaxUses = 1
	}
	if n.Lifetime == 0 {
		n.Lifetime = min(24*time.Hour, maxLifetime)
	}
	if err := n.Role.validate(); err != nil {
		return Invite{}, "", err
	}
	if n.MaxUses < 1 || n.MaxUses > maxUses {
		return Invite{}, "", inputError("max uses must be between 1 and %d", maxUses)
	}
	if n.Lifetime < time.Minute || n.Lifetime > maxLifetime {
		return Invite{}, "", inputError("invite lifetime must be between 1m and %s", maxLifetime)
	}

	now := s.timestamp()
	inv := Invite{ID: newID("i"), TenantID: tenantID, Role: n.Role, MaxUses: n.MaxUses, CreatedAt: now, ExpiresAt: now.Add(n.Lifetime)}
	var code string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if n.Short {
			if _, err := tx.ExecContext(ctx, `UPDATE invites SET revoked_at = ?
				WHERE tenant_id = ? AND short AND revoked_at IS NULL AND uses < max_uses AND expires_at > ?`, now.Unix(), tenantID, now.Unix()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE invites SET code_hash = NULL
				WHERE short AND code_hash IS NOT NULL AND (revoked_at IS NOT NULL OR uses >= max_uses OR expires_at <= ?)`, now.Unix()); err != nil {
				return err
			}
		}
		for range 20 {
			code = newSecret(longCodePrefix, 16)
			if n.Short {
				code = newShortCode()
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO invites (id, tenant_id, role, short, code_hash, max_uses, created_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (code_hash) DO NOTHING`,
				inv.ID, inv.TenantID, inv.Role, n.Short, hash(code), inv.MaxUses, inv.CreatedAt.Unix(), inv.ExpiresAt.Unix())
			if err != nil {
				return err
			}
			if added, err := res.RowsAffected(); err != nil || added == 1 {
				return err
			}
		}
		return errors.New("no free short code")
	})
	if err != nil {
		return Invite{}, "", err
	}
	return inv, code, nil
}

func newShortCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000)) // never fails; see crypto/rand
	return fmt.Sprintf("%06d", n)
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
		c, token, err = s.insertClient(ctx, tx, t.ID, clientName, role, "")
		return err
	})
	if err != nil {
		return Client{}, Tenant{}, "", err
	}
	return c, t, token, nil
}

// Backup writes a consistent copy of the state to path, replacing it.
func (s *Store) Backup(ctx context.Context, path string) error {
	tmp := path + ".part"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
