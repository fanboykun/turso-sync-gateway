// Package backup copies all tenants' databases and the gateway's state to a
// folder per day.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
	"github.com/fanboykun/turso-sync-gateway/internal/database"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
)

// StateFile is the copy of the gateway's own state. It is written last, so a
// folder that has it is from a run that reached the end.
const StateFile = "gateway.db"

const checkEvery = time.Minute

type Runner struct {
	cfg   config.Backup
	store *store.Store
	dbs   *database.Manager
	log   *slog.Logger
	now   func() time.Time
	mu    sync.Mutex // one run at a time
}

func New(cfg config.Backup, st *store.Store, dbs *database.Manager, log *slog.Logger) *Runner {
	return &Runner{cfg: cfg, store: st, dbs: dbs, log: log, now: time.Now}
}

// Result describes a finished run.
type Result struct {
	Dir       string `json:"dir"`
	Databases int    `json:"databases"`
}

// Run backs everything up now, replacing what an earlier run made today, and
// then deletes the folders of days that are too old. If any part fails it
// deletes nothing, because the old copies may be the only good ones.
func (r *Runner) Run(ctx context.Context) (Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	today := r.today()
	res := Result{Dir: filepath.Join(r.cfg.Dir, today.Format(time.DateOnly))}
	if err := os.MkdirAll(res.Dir, 0o700); err != nil {
		return res, err
	}
	tenants, err := r.store.Tenants(ctx)
	if err != nil {
		return res, err
	}
	failed := 0
	for _, t := range tenants {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		err := r.dbs.Backup(t, filepath.Join(res.Dir, t.Database()+".tar.gz"))
		switch {
		case err == nil:
			res.Databases++
		case !errors.Is(err, database.ErrNoFiles):
			failed++
			r.log.Error("backup failed", "tenant", t.Name, "error", err)
		}
	}
	if err := r.store.Backup(ctx, filepath.Join(res.Dir, StateFile)); err != nil {
		failed++
		r.log.Error("backup of the gateway's state failed", "error", err)
	}
	if failed > 0 {
		return res, fmt.Errorf("%d backups failed, see the log", failed)
	}
	r.log.Info("backup done", "databases", res.Databases, "dir", res.Dir)
	return res, r.deleteOld(today)
}

func (r *Runner) deleteOld(today time.Time) error {
	oldest := today.AddDate(0, 0, 1-r.cfg.KeepDays).Format(time.DateOnly)
	days, err := os.ReadDir(r.cfg.Dir)
	if err != nil {
		return err
	}
	for _, d := range days {
		if _, err := time.Parse(time.DateOnly, d.Name()); err != nil || !d.IsDir() || d.Name() >= oldest {
			continue // not ours, or still wanted
		}
		if err := os.RemoveAll(filepath.Join(r.cfg.Dir, d.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) today() time.Time { return r.now().In(r.cfg.Location) }

func (r *Runner) due() bool {
	now := r.today()
	if now.Hour()*60+now.Minute() < r.cfg.At.Hour*60+r.cfg.At.Minute {
		return false
	}
	_, err := os.Stat(filepath.Join(r.cfg.Dir, now.Format(time.DateOnly), StateFile))
	return err != nil
}

// Schedule makes one backup a day until ctx ends. One that was missed because
// the gateway was off is made as soon as it runs again on the same day.
func (r *Runner) Schedule(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		if r.due() {
			if _, err := r.Run(ctx); err != nil && ctx.Err() == nil {
				r.log.Error("backup incomplete", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
