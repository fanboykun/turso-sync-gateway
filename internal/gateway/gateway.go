// Package gateway is the HTTP side: authentication, the sync proxy, and the
// API for tenants, clients and invites.
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/backup"
	"github.com/fanboykun/turso-sync-gateway/internal/config"
	"github.com/fanboykun/turso-sync-gateway/internal/database"
	"github.com/fanboykun/turso-sync-gateway/internal/sqlguard"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
	"github.com/fanboykun/turso-sync-gateway/internal/upstream"
)

type Options struct {
	Config     *config.Config
	AdminToken string // empty turns the admin API off
	Store      *store.Store
	Upstreams  *upstream.Set
	Databases  *database.Manager
	Backups    *backup.Runner // nil turns backups off
	Log        *slog.Logger
}

type Gateway struct {
	cfg       *config.Config
	store     *store.Store
	upstreams *upstream.Set
	dbs       *database.Manager
	backups   *backup.Runner
	log       *slog.Logger
	adminHash *[sha256.Size]byte // nil turns the admin role off
	checkSQL  func(string) error
	slots     sync.Map // tenant ID to chan struct{}

	signups      *limiter
	joins        *limiter // attempts with a short code, per client address
	wrongGuesses *limiter // wrong short codes, by everyone together
}

func New(o Options) *Gateway {
	g := &Gateway{
		cfg: o.Config, store: o.Store, upstreams: o.Upstreams, dbs: o.Databases, backups: o.Backups, log: o.Log,
		checkSQL: sqlguard.Check,
		signups:  newLimiter(o.Config.Signup.PerHour, time.Hour),
		joins:    newLimiter(5, time.Minute),
		// Guessing one of a million codes from many addresses must stay
		// hopeless within the time a code works.
		wrongGuesses: newLimiter(100, store.MaxShortLifetime),
	}
	if o.Config.Clients.SQL == config.SQLSync {
		g.checkSQL = sqlguard.CheckSync
	}
	if adminToken := o.AdminToken; adminToken != "" {
		sum := sha256.Sum256([]byte(adminToken))
		g.adminHash = &sum
	}
	return g
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := h(w, r); err != nil {
				g.writeError(w, r, err)
			}
		})
	}

	handle("POST /db/{tenant}/{generation}/v2/pipeline", g.syncPipeline)
	handle("POST /db/{tenant}/{generation}/pull-updates", g.syncPull)

	handle("POST /v1/signup", g.signup)
	handle("POST /v1/join", g.join)
	handle("GET /v1/me", g.me)
	handle("DELETE /v1/me", g.leave)
	handle("GET /v1/tenants/{tenant}/clients", g.listClients)
	handle("POST /v1/tenants/{tenant}/clients", g.createClient)
	handle("DELETE /v1/tenants/{tenant}/clients/{id}", g.revokeClient)
	handle("GET /v1/tenants/{tenant}/invites", g.listInvites)
	handle("POST /v1/tenants/{tenant}/invites", g.createInvite)
	handle("DELETE /v1/tenants/{tenant}/invites/{id}", g.revokeInvite)

	handle("GET /v1/admin/tenants", g.adminListTenants)
	handle("POST /v1/admin/tenants", g.adminCreateTenant)
	handle("PATCH /v1/admin/tenants/{tenant}", g.adminUpdateTenant)
	handle("POST /v1/admin/backups", g.adminBackup)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if down := g.upstreams.Unavailable(); len(down) > 0 {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return g.logged(g.cors(mux))
}

// apiError is an error whose code and message are meant for the client.
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.message }

var (
	errUnauthorized = &apiError{http.StatusUnauthorized, "unauthorized", "missing, unknown or revoked token"}
	// The same answer whether or not the tenant exists.
	errWrongTenant     = &apiError{http.StatusForbidden, "wrong_tenant", "this token does not give access to this tenant"}
	errRole            = &apiError{http.StatusForbidden, "role_not_allowed", "this token's role does not allow this"}
	errTenantDisabled  = &apiError{http.StatusForbidden, "tenant_disabled", "this tenant is disabled"}
	errOldGeneration   = &apiError{http.StatusGone, "database_replaced", "the database was restored from a backup; get the new address from /v1/me and download it again"}
	errTooManyAttempts = &apiError{http.StatusTooManyRequests, "too_many_attempts", "too many attempts, try again later"}
	errUnavailable     = &apiError{http.StatusServiceUnavailable, "unavailable", "the database server is unavailable, try again shortly"}
)

func badRequest(message string) error {
	return &apiError{http.StatusBadRequest, "bad_request", message}
}

func (g *Gateway) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var api *apiError
	var input *store.InputError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &api):
	case errors.As(err, &input):
		api = &apiError{http.StatusBadRequest, "bad_request", input.Error()}
	case errors.As(err, &tooLarge):
		api = &apiError{http.StatusRequestEntityTooLarge, "too_large", "request body is too large"}
	case errors.Is(err, store.ErrNotFound):
		api = &apiError{http.StatusNotFound, "not_found", "not found"}
	case errors.Is(err, store.ErrInvalidInvite):
		api = &apiError{http.StatusForbidden, "invalid_invite", err.Error()}
	case errors.Is(err, store.ErrTenantExists):
		api = &apiError{http.StatusConflict, "tenant_exists", err.Error()}
	case errors.Is(err, store.ErrLastOwner):
		api = &apiError{http.StatusConflict, "last_owner", err.Error()}
	case errors.Is(err, store.ErrNoLabels):
		api = &apiError{http.StatusConflict, "no_labels_left", err.Error()}
	case errors.Is(err, store.ErrCapacity):
		api = &apiError{http.StatusServiceUnavailable, "capacity_reached", err.Error()}
	case errors.Is(err, database.ErrUnavailable), errors.Is(err, database.ErrNotMigrated):
		api = errUnavailable
	case errors.Is(err, database.ErrFailed):
		api = &apiError{http.StatusBadGateway, "upstream_error", err.Error()}
	case r.Context().Err() != nil:
		return // the client has gone
	default:
		g.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		api = &apiError{http.StatusInternalServerError, "internal", "internal error"}
	}
	switch api.status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", "Bearer")
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", "2")
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "60")
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	body.Error.Code, body.Error.Message = api.code, api.message
	writeJSON(w, api.status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store") // bodies can hold tokens
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

func bearerToken(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (g *Gateway) isAdmin(token string) bool {
	sum := sha256.Sum256([]byte(token))
	return g.adminHash != nil && subtle.ConstantTimeCompare(sum[:], g.adminHash[:]) == 1
}

// authenticate finds the client that the request's token belongs to.
func (g *Gateway) authenticate(r *http.Request) (store.Client, store.Tenant, error) {
	token := bearerToken(r)
	if token == "" {
		return store.Client{}, store.Tenant{}, errUnauthorized
	}
	c, t, err := g.store.Authenticate(r.Context(), token)
	if errors.Is(err, store.ErrNotFound) {
		err = errUnauthorized
	}
	if e := entryOf(r); e != nil && err == nil {
		e.tenant, e.client = t.Name, c.ID
	}
	return c, t, err
}

// authorizeClient checks that the request carries a token of a client of the
// tenant named in the path, with one of the given roles.
func (g *Gateway) authorizeClient(r *http.Request, roles ...store.Role) (store.Client, store.Tenant, error) {
	c, t, err := g.authenticate(r)
	switch {
	case err != nil:
	case t.Name != r.PathValue("tenant"):
		err = errWrongTenant
	case t.Disabled:
		err = errTenantDisabled
	case !slices.Contains(roles, c.Role):
		err = errRole
	}
	if err != nil {
		return store.Client{}, store.Tenant{}, err
	}
	return c, t, nil
}

// authorizeSync is authorizeClient for the sync routes, which also name the
// generation of the database that the client has a copy of.
func (g *Gateway) authorizeSync(r *http.Request, roles ...store.Role) (store.Client, store.Tenant, error) {
	c, t, err := g.authorizeClient(r, roles...)
	if err == nil && r.PathValue("generation") != strconv.FormatInt(t.Generation, 10) {
		err = errOldGeneration
	}
	return c, t, err
}

// authorizeManager admits the tenant's owners and the admin.
func (g *Gateway) authorizeManager(r *http.Request) (t store.Tenant, by manager, err error) {
	if g.isAdmin(bearerToken(r)) {
		t, err = g.store.Tenant(r.Context(), r.PathValue("tenant"))
		return t, manager{admin: true}, err
	}
	c, t, err := g.authorizeClient(r, store.RoleOwner)
	return t, manager{clientID: c.ID}, err
}

type manager struct {
	admin    bool
	clientID string // of the owner, unless admin
}

func (g *Gateway) authorizeAdmin(r *http.Request) error {
	if !g.isAdmin(bearerToken(r)) {
		return errUnauthorized
	}
	return nil
}

// cors lets browser clients (the WASM SDK) call the gateway. Tokens are sent
// explicitly, never as cookies, so credentials mode stays off.
func (g *Gateway) cors(next http.Handler) http.Handler {
	allowed := g.cfg.Server.CORSOrigins
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && len(allowed) > 0 {
			w.Header().Add("Vary", "Origin")
			if slices.Contains(allowed, "*") || slices.Contains(allowed, origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				if r.Method == http.MethodOptions {
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE")
					w.Header().Set("Access-Control-Allow-Headers",
						"Authorization, Content-Type, x-turso-encryption-key, x-turso-encryption-cipher")
					w.Header().Set("Access-Control-Max-Age", "600")
				}
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type logEntry struct{ tenant, client string }

type logEntryKey struct{}

func entryOf(r *http.Request) *logEntry {
	e, _ := r.Context().Value(logEntryKey{}).(*logEntry)
	return e
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the deadlines.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (g *Gateway) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		entry := &logEntry{}
		r = r.WithContext(context.WithValue(r.Context(), logEntryKey{}, entry))
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

		level := slog.LevelInfo
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			level = slog.LevelDebug
		}
		g.log.Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"duration", time.Since(start).Round(time.Millisecond), "ip", g.clientIP(r),
			"tenant", entry.tenant, "client", entry.client)
	})
}

// clientIP is for logs and rate limits. It believes the configured header only
// as far back as trusted proxies vouch for it: the rightmost untrusted address
// is the client. A header with a single address is the simplest case of that.
func (g *Gateway) clientIP(r *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip := peer.Addr()
	hops := strings.Split(strings.Join(r.Header.Values(g.cfg.Server.ClientIPHeader), ","), ",")
	for i := len(hops) - 1; i >= 0 && g.trustedProxy(ip); i-- {
		previous, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		ip = previous
	}
	return ip.Unmap()
}

func (g *Gateway) trustedProxy(ip netip.Addr) bool {
	return slices.ContainsFunc(g.cfg.Server.TrustedProxies, func(p netip.Prefix) bool { return p.Contains(ip.Unmap()) })
}
