package gateway

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/store"
)

const maxAPIBodyBytes = 16 << 10

// decode reads a JSON body. An empty body is an empty object.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := readBody(w, r, maxAPIBodyBytes)
	if err != nil || len(body) == 0 {
		return err
	}
	if err := json.Unmarshal(body, v, json.RejectUnknownMembers(true)); err != nil {
		return badRequest("invalid JSON body: " + err.Error())
	}
	return nil
}

// membership is what a client needs to know about itself.
type membership struct {
	Tenant     string     `json:"tenant"`
	ClientID   string     `json:"client_id"`
	Role       store.Role `json:"role"`
	Label      string     `json:"label,omitzero"`
	Generation int64      `json:"generation"`
	SyncPath   string     `json:"sync_path"`
	SyncURL    string     `json:"sync_url,omitzero"` // needs server.public_url
}

// credentials is the only response that holds a client's token.
type credentials struct {
	membership
	Token string `json:"token"`
}

// SyncPath is where a tenant's clients sync, relative to the gateway's URL.
func SyncPath(t store.Tenant) string { return fmt.Sprintf("/db/%s/%d", t.Name, t.Generation) }

func (g *Gateway) membership(t store.Tenant, c store.Client) membership {
	m := membership{Tenant: t.Name, ClientID: c.ID, Role: c.Role, Label: c.Label, Generation: t.Generation, SyncPath: SyncPath(t)}
	if g.cfg.Server.PublicURL != "" {
		m.SyncURL = g.cfg.Server.PublicURL + m.SyncPath
	}
	return m
}

// signup creates a tenant for a client that nobody knows yet.
func (g *Gateway) signup(w http.ResponseWriter, r *http.Request) error {
	if !g.cfg.Signup.Enabled {
		return store.ErrNotFound
	}
	in := struct {
		ClientName string   `json:"client_name"`
		Label      string   `json:"label"`
		UsedLabels []string `json:"used_labels"`
	}{ClientName: "owner"}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if !g.signups.allow(limitKey(g.clientIP(r))) {
		return errTooManyAttempts
	}
	id := store.NewTenantID()
	t, owner, token, err := g.createTenant(r.Context(), store.NewTenant{
		ID: id, Name: id, Upstream: g.cfg.DefaultUpstream,
		OwnerName: in.ClientName, OwnerLabel: in.Label, UsedLabels: in.UsedLabels,
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, credentials{g.membership(t, owner), token})
	return nil
}

// createTenant makes the database first, so that a tenant that exists can be
// used, and one that cannot be used does not count.
func (g *Gateway) createTenant(ctx context.Context, n store.NewTenant) (store.Tenant, store.Client, string, error) {
	fail := func(err error) (store.Tenant, store.Client, string, error) {
		return store.Tenant{}, store.Client{}, "", err
	}
	up, ok := g.upstreams.Get(n.Upstream)
	if !ok {
		return fail(badRequest("no such upstream"))
	}
	n.MaxOnUpstream = up.MaxDatabases
	if err := g.store.CheckRoom(ctx, n); err != nil {
		return fail(err)
	}
	// A client that hangs up must not leave the tenant half made.
	ctx = context.WithoutCancel(ctx)
	version, err := g.dbs.Create(ctx, store.Tenant{ID: n.ID, Name: n.Name, Upstream: n.Upstream, Generation: 1})
	if err != nil {
		return fail(err)
	}
	n.MigratedTo = version
	t, owner, token, err := g.store.CreateTenant(ctx, n)
	if err != nil {
		return fail(err)
	}
	g.log.Info("tenant created", "tenant", t.Name, "upstream", t.Upstream, "client", owner.ID)
	return t, owner, token, nil
}

func (g *Gateway) join(w http.ResponseWriter, r *http.Request) error {
	in := struct {
		Code       string `json:"code"`
		ClientName string `json:"client_name"`
	}{ClientName: "client"}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	guessable := !store.IsLongCode(in.Code)
	if guessable && (g.wrongGuesses.full(everyone) || !g.joins.allow(limitKey(g.clientIP(r)))) {
		return errTooManyAttempts
	}
	c, t, token, err := g.store.Join(r.Context(), in.Code, in.ClientName)
	if err != nil {
		if guessable && errors.Is(err, store.ErrInvalidInvite) {
			g.wrongGuesses.allow(everyone)
		}
		return err
	}
	g.log.Info("client joined", "tenant", t.Name, "client", c.ID, "role", c.Role)
	writeJSON(w, http.StatusCreated, credentials{g.membership(t, c), token})
	return nil
}

func (g *Gateway) me(w http.ResponseWriter, r *http.Request) error {
	c, t, err := g.authenticate(r)
	if err != nil {
		return err
	}
	if t.Disabled {
		return errTenantDisabled
	}
	writeJSON(w, http.StatusOK, g.membership(t, c))
	return nil
}

func (g *Gateway) leave(w http.ResponseWriter, r *http.Request) error {
	c, t, err := g.authenticate(r)
	if err != nil {
		return err
	}
	return g.removeClient(w, r, t, c.ID, false)
}

func (g *Gateway) removeClient(w http.ResponseWriter, r *http.Request, t store.Tenant, clientID string, force bool) error {
	if err := g.store.RevokeClient(r.Context(), t.ID, clientID, force); err != nil {
		return err
	}
	g.log.Info("client removed", "tenant", t.Name, "client", clientID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (g *Gateway) listClients(w http.ResponseWriter, r *http.Request) error {
	t, by, err := g.authorizeManager(r)
	if err != nil {
		return err
	}
	clients, err := g.store.Clients(r.Context(), t.ID)
	if err != nil {
		return err
	}
	type item struct {
		store.Client
		Me bool `json:"me"` // the client that asks
	}
	items := []item{}
	for _, c := range clients {
		if c.RevokedAt == nil {
			items = append(items, item{c, c.ID == by.clientID})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": items})
	return nil
}

// createClient is for an app's server, which knows its users and needs no invite.
func (g *Gateway) createClient(w http.ResponseWriter, r *http.Request) error {
	t, _, err := g.authorizeManager(r)
	if err != nil {
		return err
	}
	in := struct {
		Name string     `json:"name"`
		Role store.Role `json:"role"`
	}{Role: store.RoleMember}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	c, token, err := g.store.AddClient(r.Context(), t.ID, in.Name, in.Role)
	if err != nil {
		return err
	}
	g.log.Info("client created", "tenant", t.Name, "client", c.ID, "role", c.Role)
	writeJSON(w, http.StatusCreated, credentials{g.membership(t, c), token})
	return nil
}

func (g *Gateway) revokeClient(w http.ResponseWriter, r *http.Request) error {
	t, by, err := g.authorizeManager(r)
	if err != nil {
		return err
	}
	return g.removeClient(w, r, t, r.PathValue("id"), by.admin)
}

func (g *Gateway) listInvites(w http.ResponseWriter, r *http.Request) error {
	t, _, err := g.authorizeManager(r)
	if err != nil {
		return err
	}
	invites, err := g.store.Invites(r.Context(), t.ID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"invites": invites})
	return nil
}

func (g *Gateway) createInvite(w http.ResponseWriter, r *http.Request) error {
	t, _, err := g.authorizeManager(r)
	if err != nil {
		return err
	}
	var in struct {
		Role      store.Role `json:"role"`
		MaxUses   int        `json:"max_uses"`
		ExpiresIn string     `json:"expires_in"`
		Short     bool       `json:"short"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	n := store.NewInvite{Role: in.Role, MaxUses: in.MaxUses, Short: in.Short}
	if in.ExpiresIn != "" {
		if n.Lifetime, err = time.ParseDuration(in.ExpiresIn); err != nil || n.Lifetime == 0 {
			return badRequest(`expires_in must be a duration such as "24h" or "30m"`)
		}
	}
	invite, code, err := g.store.CreateInvite(r.Context(), t.ID, n)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"invite": invite, "code": code,
		// For showing a countdown without trusting the device's clock.
		"expires_in_seconds": int(invite.ExpiresAt.Sub(invite.CreatedAt).Seconds()),
	})
	return nil
}

func (g *Gateway) revokeInvite(w http.ResponseWriter, r *http.Request) error {
	t, _, err := g.authorizeManager(r)
	if err != nil {
		return err
	}
	if err := g.store.RevokeInvite(r.Context(), t.ID, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (g *Gateway) adminListTenants(w http.ResponseWriter, r *http.Request) error {
	if err := g.authorizeAdmin(r); err != nil {
		return err
	}
	tenants, err := g.store.Tenants(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenants": tenants})
	return nil
}

func (g *Gateway) adminCreateTenant(w http.ResponseWriter, r *http.Request) error {
	if err := g.authorizeAdmin(r); err != nil {
		return err
	}
	in := struct {
		Name       string   `json:"name"`
		Upstream   string   `json:"upstream"`
		ClientName string   `json:"client_name"`
		Label      string   `json:"label"`
		UsedLabels []string `json:"used_labels"`
	}{Upstream: g.cfg.DefaultUpstream, ClientName: "owner"}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	t, owner, token, err := g.createTenant(r.Context(), store.NewTenant{
		ID: store.NewTenantID(), Name: in.Name, Upstream: in.Upstream,
		OwnerName: in.ClientName, OwnerLabel: in.Label, UsedLabels: slices.Clone(in.UsedLabels),
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{"tenant": t, "owner": credentials{g.membership(t, owner), token}})
	return nil
}

func (g *Gateway) adminUpdateTenant(w http.ResponseWriter, r *http.Request) error {
	if err := g.authorizeAdmin(r); err != nil {
		return err
	}
	var in struct {
		Disabled *bool `json:"disabled"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.Disabled == nil {
		return badRequest("disabled is required")
	}
	name := r.PathValue("tenant")
	if err := g.store.SetTenantDisabled(r.Context(), name, *in.Disabled); err != nil {
		return err
	}
	g.log.Info("tenant updated", "tenant", name, "disabled", *in.Disabled)
	t, err := g.store.Tenant(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant": t})
	return nil
}

func (g *Gateway) adminBackup(w http.ResponseWriter, r *http.Request) error {
	if err := g.authorizeAdmin(r); err != nil {
		return err
	}
	if g.backups == nil {
		return badRequest("backup.dir is not configured")
	}
	res, err := g.backups.Run(context.WithoutCancel(r.Context()))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, res)
	return nil
}
