package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newTenant(t *testing.T, s *Store, name string) (Tenant, Client, string) {
	t.Helper()
	tenant, owner, token, err := s.CreateTenant(t.Context(), name, "local", 10)
	if err != nil {
		t.Fatal(err)
	}
	return tenant, owner, token
}

func TestTenantLimits(t *testing.T) {
	s, ctx := open(t), t.Context()
	newTenant(t, s, "a")
	if _, _, _, err := s.CreateTenant(ctx, "a", "local", 10); !errors.Is(err, ErrTenantExists) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, _, _, err := s.CreateTenant(ctx, "b", "local", 1); !errors.Is(err, ErrUpstreamFull) {
		t.Errorf("full upstream: %v", err)
	}
	if _, _, _, err := s.CreateTenant(ctx, "b", "other", 1); err != nil {
		t.Errorf("another upstream has room: %v", err)
	}
	var input *InputError
	if _, _, _, err := s.CreateTenant(ctx, "../b", "local", 10); !errors.As(err, &input) {
		t.Errorf("bad name: %v", err)
	}
}

func TestRevocationIsImmediate(t *testing.T) {
	s, ctx := open(t), t.Context()
	tenant, owner, ownerToken := newTenant(t, s, "a")
	c, token, err := s.AddClient(ctx, tenant.ID, "phone", RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	if got, gotTenant, err := s.Authenticate(ctx, token); err != nil || got.ID != c.ID || gotTenant.ID != tenant.ID {
		t.Fatal(got, gotTenant, err)
	}
	other, _, _ := newTenant(t, s, "b")
	if err := s.RevokeClient(ctx, other.ID, c.ID, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked through another tenant: %v", err)
	}
	if err := s.RevokeClient(ctx, tenant.ID, c.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Authenticate(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked token still works: %v", err)
	}
	if err := s.RevokeClient(ctx, tenant.ID, owner.ID, false); !errors.Is(err, ErrLastOwner) {
		t.Fatalf("last owner: %v", err)
	}
	if _, _, err := s.Authenticate(ctx, ownerToken); err != nil {
		t.Fatal(err)
	}
}

func TestInviteCannotBeOverused(t *testing.T) {
	s, ctx := open(t), t.Context()
	tenant, _, _ := newTenant(t, s, "a")
	_, code, err := s.CreateInvite(ctx, tenant.ID, RoleMember, 3, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 12)
	for range cap(results) {
		wg.Go(func() {
			_, _, _, err := s.Join(ctx, code, "device")
			results <- err
		})
	}
	wg.Wait()
	close(results)
	joined := 0
	for err := range results {
		if err == nil {
			joined++
		} else if !errors.Is(err, ErrInvalidInvite) {
			t.Error(err)
		}
	}
	if joined != 3 {
		t.Fatalf("%d clients joined with a 3-use invite", joined)
	}
}

func TestUnusableInvites(t *testing.T) {
	s, ctx := open(t), t.Context()
	tenant, _, _ := newTenant(t, s, "a")
	start := time.Now()
	invite := func() (Invite, string) {
		i, code, err := s.CreateInvite(ctx, tenant.ID, RoleReader, 1, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return i, code
	}
	expect := func(what, code string, want error) {
		t.Helper()
		if _, _, _, err := s.Join(ctx, code, "x"); !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", what, err, want)
		}
	}

	expect("unknown", "tsi_nope", ErrInvalidInvite)

	i, code := invite()
	if err := s.RevokeInvite(ctx, tenant.ID, i.ID); err != nil {
		t.Fatal(err)
	}
	expect("revoked", code, ErrInvalidInvite)

	_, code = invite()
	s.now = func() time.Time { return start.Add(time.Hour + time.Second) }
	expect("expired", code, ErrInvalidInvite)
	s.now = time.Now

	_, code = invite()
	if err := s.SetTenantDisabled(ctx, "a", true); err != nil {
		t.Fatal(err)
	}
	expect("disabled tenant", code, ErrInvalidInvite)
	if err := s.SetTenantDisabled(ctx, "a", false); err != nil {
		t.Fatal(err)
	}

	// A rejected client name must not use up the invite.
	if _, _, _, err := s.Join(ctx, code, " "); err == nil {
		t.Error("blank name accepted")
	}
	c, _, _, err := s.Join(ctx, code, "tablet")
	if err != nil || c.Role != RoleReader {
		t.Fatal(c, err)
	}
	expect("used up", code, ErrInvalidInvite)
}

func TestSecretsAreNotStored(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	tenant, _, token := newTenant(t, s, "a")
	_, code, err := s.CreateInvite(t.Context(), tenant.ID, RoleMember, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(token)) || bytes.Contains(raw, []byte(code)) {
			t.Fatalf("%s holds a secret", f)
		}
	}
}

func TestInstanceLock(t *testing.T) {
	dir := t.TempDir()
	release, err := LockInstance(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockInstance(t.Context(), dir); err == nil {
		t.Fatal("locked twice")
	}
	release()
	release, err = LockInstance(t.Context(), dir)
	if err != nil {
		t.Fatalf("not released: %v", err)
	}
	release()
}
