// Package upstream finds, runs and supervises tursodb sync servers.
package upstream

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/fanboykun/turso-sync-gateway/internal/config"
)

// ErrUnavailable means a managed tursodb is starting, restarting or stopped.
var ErrUnavailable = errors.New("upstream is not running")

type Upstream struct {
	Name         string
	MaxDatabases int
	DataDir      string // empty if its files are not on this machine

	base atomic.Pointer[url.URL] // nil while a managed server is down
	run  func(context.Context)   // nil for an external server
}

// URL returns the server's current base URL. A managed server gets a new port
// each time it starts, so do not keep the result.
func (u *Upstream) URL() (*url.URL, error) {
	if base := u.base.Load(); base != nil {
		return base, nil
	}
	return nil, ErrUnavailable
}

type Set struct {
	all    map[string]*Upstream
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Start starts every managed server and returns without waiting for them.
// hiddenEnv names an environment variable to withhold from them.
func Start(cfg []config.Upstream, hiddenEnv string, log *slog.Logger) (*Set, error) {
	s := &Set{all: map[string]*Upstream{}}
	for _, c := range cfg {
		u := &Upstream{Name: c.Name, MaxDatabases: c.MaxDatabases, DataDir: c.DataDir}
		if c.Managed != nil {
			m, err := newManaged(c, hiddenEnv, &u.base, log.With("upstream", c.Name))
			if err != nil {
				return nil, err
			}
			u.run = m.run
		} else {
			base, err := url.Parse(c.URL)
			if err != nil {
				return nil, err
			}
			u.base.Store(base)
		}
		s.all[c.Name] = u
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	for _, u := range s.all {
		if u.run != nil {
			s.wg.Go(func() { u.run(ctx) })
		}
	}
	return s, nil
}

// Stop stops the managed servers and waits for them to exit.
func (s *Set) Stop() {
	s.cancel()
	s.wg.Wait()
}

func (s *Set) Get(name string) (*Upstream, bool) {
	u, ok := s.all[name]
	return u, ok
}

// All returns every upstream, in no particular order.
func (s *Set) All() []*Upstream { return slices.Collect(maps.Values(s.all)) }

// Unavailable lists the managed servers that are not running.
func (s *Set) Unavailable() []string {
	names := []string{}
	for name, u := range s.all {
		if _, err := u.URL(); err != nil {
			names = append(names, name)
		}
	}
	return names
}
