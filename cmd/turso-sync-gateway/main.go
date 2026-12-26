// Command turso-sync-gateway puts authentication and tenants in front of the
// Turso sync server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	_ "time/tzdata" // backup.timezone, also on systems without zone files

	"github.com/fanboykun/turso-sync-gateway/internal/backup"
	"github.com/fanboykun/turso-sync-gateway/internal/config"
	"github.com/fanboykun/turso-sync-gateway/internal/database"
	"github.com/fanboykun/turso-sync-gateway/internal/gateway"
	"github.com/fanboykun/turso-sync-gateway/internal/schema"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
	"github.com/fanboykun/turso-sync-gateway/internal/upstream"
)

// version is set by the Makefile.
var version = "dev"

const usage = `Usage: turso-sync-gateway <command> [flags]

  init           [--dir D] [--listen A] [--public-url U]
                                           write a config and admin token
  serve                                    run the gateway
  check-config                             validate the config file
  service-file   [--name N] [--user U]     print a systemd or launchd service file

  tenant create  --name N [--upstream U]   create a tenant and its owner's token
  tenant list
  tenant disable --name N                  block all of a tenant's clients
  tenant enable  --name N
  tenant restore --name N --file F         replace a tenant's data with a backup

  invite create  --tenant T [--role R] [--max-uses 1] [--expires-in 24h] [--short]
                                           --short makes a 6-digit code for 10 minutes
  invite list    --tenant T
  invite revoke  --tenant T --id I

  client add     --tenant T --name N [--role R]   create a client without an invite
  client list    --tenant T
  client revoke  --tenant T --id C

  version

Every command but init takes --config FILE. The default is the gateway.yaml next
to this program or, if there is none, in the current folder. Roles are owner,
member and reader. All commands work while the gateway is running.
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	name := ""
	if len(args) > 0 {
		name, args = args[0], args[1:]
	}
	switch name {
	case "tenant", "invite", "client":
		if len(args) > 0 {
			name, args = name+" "+args[0], args[1:]
		}
	case "version", "--version":
		fmt.Fprintf(out, "turso-sync-gateway %s\n", buildVersion())
		return nil
	case "init":
		return initCommand(args, out)
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	}

	cmd, ok := commands[name]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", name)
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigPath(), "config `file`")
	do := cmd(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return do(ctx, cfg, out)
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" && info.Main.Version != "" {
		return info.Main.Version
	}
	return version
}

type action func(context.Context, *config.Config, io.Writer) error

// commands maps a name to a function that declares its flags and returns what
// to do once they are parsed.
var commands = map[string]func(*flag.FlagSet) action{
	"serve": func(*flag.FlagSet) action { return serve },

	"check-config": func(*flag.FlagSet) action {
		return func(_ context.Context, cfg *config.Config, out io.Writer) error {
			if _, err := cfg.AdminToken(); err != nil {
				return err
			}
			if _, err := loadSchema(cfg); err != nil {
				return err
			}
			fmt.Fprintln(out, "config is valid")
			return nil
		}
	},

	"service-file": func(fs *flag.FlagSet) action {
		name := fs.String("name", "", "`name` of the service (default: the config's folder)")
		userName := fs.String("user", "", "`user` it runs as (default: you)")
		return func(_ context.Context, cfg *config.Config, out io.Writer) error {
			path := fs.Lookup("config").Value.String()
			n, err := serviceName(*name, path)
			if err != nil {
				return err
			}
			return serviceFile(cfg, path, n, *userName, out)
		}
	},

	"tenant create": func(fs *flag.FlagSet) action {
		name := fs.String("name", "", "tenant name")
		up := fs.String("upstream", "", "upstream (default: default_upstream)")
		return withStore(func(ctx context.Context, cfg *config.Config, st *store.Store, out io.Writer) error {
			if *up == "" {
				*up = cfg.DefaultUpstream
			}
			for _, u := range cfg.Upstreams {
				if u.Name == *up {
					// The running gateway sets up the database on first use.
					t, c, token, err := st.CreateTenant(ctx, store.NewTenant{
						ID: store.NewTenantID(), Name: *name, Upstream: u.Name, MaxOnUpstream: u.MaxDatabases, OwnerName: "owner",
					})
					if err != nil {
						return err
					}
					printCredentials(out, cfg, t, c, token)
					return nil
				}
			}
			return fmt.Errorf("no upstream is named %q", *up)
		})
	},
	"tenant list": func(*flag.FlagSet) action {
		return withStore(func(ctx context.Context, _ *config.Config, st *store.Store, out io.Writer) error {
			tenants, err := st.Tenants(ctx)
			if err != nil {
				return err
			}
			return table(out, "NAME\tUPSTREAM\tSTATUS\tCREATED\tDATABASE", tenants, func(t store.Tenant) []any {
				status := "active"
				if t.Disabled {
					status = "disabled"
				}
				return []any{t.Name, t.Upstream, status, date(&t.CreatedAt), t.Database()}
			})
		})
	},
	"tenant disable": setDisabled(true),
	"tenant enable":  setDisabled(false),
	"tenant restore": func(fs *flag.FlagSet) action {
		name := fs.String("name", "", "tenant name")
		file := fs.String("file", "", "backup `file`, e.g. backups/2026-01-31/<database>.tar.gz")
		return withStore(func(ctx context.Context, cfg *config.Config, st *store.Store, out io.Writer) error {
			return restore(ctx, cfg, st, *name, *file, out)
		})
	},

	"invite create": func(fs *flag.FlagSet) action {
		role := fs.String("role", string(store.RoleMember), "owner, member or reader")
		uses := fs.Int("max-uses", 0, "how many clients may join (default 1)")
		lifetime := fs.Duration("expires-in", 0, "how long the code works (default 24h, or 10m with --short)")
		short := fs.Bool("short", false, "make a 6-digit code")
		return withTenant(fs, func(ctx context.Context, cfg *config.Config, st *store.Store, t store.Tenant, out io.Writer) error {
			inv, code, err := st.CreateInvite(ctx, t.ID, store.NewInvite{Role: store.Role(*role), MaxUses: *uses, Lifetime: *lifetime, Short: *short})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "invite:   %s\nrole:     %s\nuses:     %d\nexpires:  %s\ncode:     %s\n\nThe code is shown only once.\n",
				inv.ID, inv.Role, inv.MaxUses, date(&inv.ExpiresAt), code)
			return nil
		})
	},
	"invite list": func(fs *flag.FlagSet) action {
		return withTenant(fs, func(ctx context.Context, _ *config.Config, st *store.Store, t store.Tenant, out io.Writer) error {
			invites, err := st.Invites(ctx, t.ID)
			if err != nil {
				return err
			}
			return table(out, "ID\tROLE\tUSED\tEXPIRES\tREVOKED", invites, func(i store.Invite) []any {
				return []any{i.ID, i.Role, fmt.Sprintf("%d/%d", i.Uses, i.MaxUses), date(&i.ExpiresAt), date(i.RevokedAt)}
			})
		})
	},
	"invite revoke": func(fs *flag.FlagSet) action {
		id := fs.String("id", "", "invite ID")
		return withTenant(fs, func(ctx context.Context, _ *config.Config, st *store.Store, t store.Tenant, out io.Writer) error {
			return st.RevokeInvite(ctx, t.ID, *id)
		})
	},

	"client add": func(fs *flag.FlagSet) action {
		name := fs.String("name", "", "client name")
		role := fs.String("role", string(store.RoleMember), "owner, member or reader")
		return withTenant(fs, func(ctx context.Context, cfg *config.Config, st *store.Store, t store.Tenant, out io.Writer) error {
			c, token, err := st.AddClient(ctx, t.ID, *name, store.Role(*role))
			if err != nil {
				return err
			}
			printCredentials(out, cfg, t, c, token)
			return nil
		})
	},
	"client list": func(fs *flag.FlagSet) action {
		return withTenant(fs, func(ctx context.Context, _ *config.Config, st *store.Store, t store.Tenant, out io.Writer) error {
			clients, err := st.Clients(ctx, t.ID)
			if err != nil {
				return err
			}
			return table(out, "ID\tNAME\tROLE\tLABEL\tCREATED\tLAST SEEN\tREVOKED", clients, func(c store.Client) []any {
				return []any{c.ID, c.Name, c.Role, c.Label, date(&c.CreatedAt), date(c.LastSeenAt), date(c.RevokedAt)}
			})
		})
	},
	"client revoke": func(fs *flag.FlagSet) action {
		id := fs.String("id", "", "client ID")
		return withTenant(fs, func(ctx context.Context, _ *config.Config, st *store.Store, t store.Tenant, out io.Writer) error {
			return st.RevokeClient(ctx, t.ID, *id, true)
		})
	},
}

func withStore(fn func(context.Context, *config.Config, *store.Store, io.Writer) error) action {
	return func(ctx context.Context, cfg *config.Config, out io.Writer) error {
		st, err := store.Open(ctx, cfg.StateDir, cfg.Clients.Labels)
		if err != nil {
			return err
		}
		defer st.Close()
		return fn(ctx, cfg, st, out)
	}
}

func withTenant(fs *flag.FlagSet, fn func(context.Context, *config.Config, *store.Store, store.Tenant, io.Writer) error) action {
	tenant := fs.String("tenant", "", "tenant name")
	return withStore(func(ctx context.Context, cfg *config.Config, st *store.Store, out io.Writer) error {
		t, err := st.Tenant(ctx, *tenant)
		if err != nil {
			return fmt.Errorf("tenant %q: %w", *tenant, err)
		}
		return fn(ctx, cfg, st, t, out)
	})
}

func setDisabled(disabled bool) func(*flag.FlagSet) action {
	return func(fs *flag.FlagSet) action {
		name := fs.String("name", "", "tenant name")
		return withStore(func(ctx context.Context, _ *config.Config, st *store.Store, _ io.Writer) error {
			if err := st.SetTenantDisabled(ctx, *name, disabled); err != nil {
				return fmt.Errorf("tenant %q: %w", *name, err)
			}
			return nil
		})
	}
}

func loadSchema(cfg *config.Config) (schema.Set, error) {
	if cfg.MigrationsDir == "" {
		return schema.Set{}, nil
	}
	return schema.Load(cfg.MigrationsDir)
}

// restore works while the gateway is running: the backup becomes a new database
// and the old one is left as it is.
func restore(ctx context.Context, cfg *config.Config, st *store.Store, name, file string, out io.Writer) error {
	t, err := st.Tenant(ctx, name)
	if err != nil {
		return fmt.Errorf("tenant %q: %w", name, err)
	}
	if !strings.HasPrefix(filepath.Base(file), t.ID+"_") {
		return fmt.Errorf("%q is not a backup of tenant %s, whose backups are called %s_<number>.tar.gz", file, name, t.ID)
	}
	dataDir := ""
	for _, u := range cfg.Upstreams {
		if u.Name == t.Upstream {
			dataDir = u.DataDir
		}
	}
	if dataDir == "" {
		return fmt.Errorf("the files of upstream %q are not on this machine, or its data_dir is not set", t.Upstream)
	}
	next := t
	next.Generation++
	if err := database.Restore(file, dataDir, next.Database()); err != nil {
		return err
	}
	if err := st.NextGeneration(ctx, t); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s now uses %s. The old data is still in %s.\nClients must download the database again from their new sync URL; see GET /v1/me.\n",
		name, next.Database(), filepath.Join(dataDir, t.Database()))
	return nil
}

func printCredentials(out io.Writer, cfg *config.Config, t store.Tenant, c store.Client, token string) {
	base := cfg.Server.PublicURL
	if base == "" {
		base = "http://" + cfg.Server.Listen
	}
	fmt.Fprintf(out, "tenant:   %s\nrole:     %s\nsync url: %s%s\ntoken:    %s\n\nThe token is shown only once.\n",
		t.Name, c.Role, base, gateway.SyncPath(t), token)
}

func table[T any](out io.Writer, header string, rows []T, cells func(T) []any) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, header)
	for _, r := range rows {
		for i, c := range cells(r) {
			if i > 0 {
				fmt.Fprint(w, "\t")
			}
			fmt.Fprint(w, c)
		}
		fmt.Fprintln(w)
	}
	return w.Flush()
}

func date(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format("2006-01-02 15:04Z")
}

const shutdownTimeout = 30 * time.Second

func serve(ctx context.Context, cfg *config.Config, _ io.Writer) error {
	opts := &slog.HandlerOptions{Level: cfg.Log.Level}
	log := slog.New(slog.NewTextHandler(os.Stderr, opts))
	if cfg.Log.Format == "json" {
		log = slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	adminToken, err := cfg.AdminToken()
	if err != nil {
		return err
	}

	migrations, err := loadSchema(cfg)
	if err != nil {
		return err
	}

	unlock, err := store.LockInstance(ctx, cfg.StateDir)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := store.Open(ctx, cfg.StateDir, cfg.Clients.Labels)
	if err != nil {
		return err
	}
	defer st.Close()

	// Listen first, so that a port conflict fails before tursodb is started.
	listener, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	ups, err := upstream.Start(cfg.Upstreams, cfg.Admin.TokenEnv, log)
	if err != nil {
		return err
	}
	defer ups.Stop()

	dbs := database.New(ups, migrations, cfg.Limits.UpstreamTimeout, st.SetMigrated, log)
	tenants, err := st.Tenants(ctx)
	if err != nil {
		return err
	}
	var backups *backup.Runner
	var upkeep sync.WaitGroup
	defer upkeep.Wait()
	background, stopUpkeep := context.WithCancel(ctx)
	defer stopUpkeep()
	upkeep.Go(func() { dbs.MigrateAll(background, tenants) })
	if cfg.Backup.Dir != "" {
		backups = backup.New(cfg.Backup, st, dbs, log)
		upkeep.Go(func() { backups.Schedule(background) })
		for _, u := range ups.All() {
			if u.DataDir == "" {
				log.Warn("no backups of this upstream, because its data_dir is not set", "upstream", u.Name)
			}
		}
	}
	if cfg.Signup.Enabled && len(cfg.Server.TrustedProxies) == 0 {
		log.Warn("signup is on without trusted_proxies; behind a proxy, all clients would share one rate limit")
	}

	useTLS := cfg.Server.TLS.CertFile != ""
	if addr, ok := listener.Addr().(*net.TCPAddr); ok && !useTLS && !addr.IP.IsLoopback() {
		log.Warn("serving plain HTTP beyond this machine; tokens are readable on the network unless a proxy adds TLS", "address", addr.String())
	}
	srv := &http.Server{
		Handler:           gateway.New(gateway.Options{Config: cfg, AdminToken: adminToken, Store: st, Upstreams: ups, Databases: dbs, Backups: backups, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	failed := make(chan error, 1)
	go func() {
		if useTLS {
			failed <- srv.ServeTLS(listener, cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile)
		} else {
			failed <- srv.Serve(listener)
		}
	}()
	log.Info("gateway is listening", "address", listener.Addr().String(), "tls", useTLS, "version", buildVersion())

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("some requests were cut off", "error", err)
		srv.Close()
	}
	return nil
}
