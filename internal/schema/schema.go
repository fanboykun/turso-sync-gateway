// Package schema loads an app's SQL migrations, which the gateway applies to
// every tenant's database.
package schema

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Migration struct {
	Name       string
	Version    int64 // ascending; a database remembers the highest it has
	Hash       string
	Statements []string
}

// Set is an app's migrations, oldest first. The zero value has none.
type Set struct {
	Migrations []Migration
	// Table is where a database records its migrations. For a Drizzle folder it
	// is Drizzle's own, so that the app's migrator finds nothing left to do.
	Table string
}

// Latest is the version of the newest migration, or 0.
func (s Set) Latest() int64 {
	if len(s.Migrations) == 0 {
		return 0
	}
	return s.Migrations[len(s.Migrations)-1].Version
}

// Load reads a folder made by drizzle-kit, recognised by its journal, or a
// folder of files such as 001_init.sql, whose number is the version.
func Load(dir string) (Set, error) {
	set, err := loadDrizzle(dir)
	if errors.Is(err, fs.ErrNotExist) {
		set, err = loadPlain(dir)
	}
	if err != nil {
		return Set{}, fmt.Errorf("migrations: %w", err)
	}
	if len(set.Migrations) == 0 {
		return Set{}, fmt.Errorf("migrations: none found in %s", dir)
	}
	for i, m := range set.Migrations {
		if m.Version <= 0 || i > 0 && m.Version <= set.Migrations[i-1].Version {
			return Set{}, fmt.Errorf("migrations: %s is not newer than the one before it", m.Name)
		}
		if len(m.Statements) == 0 {
			return Set{}, fmt.Errorf("migrations: %s has no statements", m.Name)
		}
	}
	return set, nil
}

func loadDrizzle(dir string) (Set, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta", "_journal.json"))
	if err != nil {
		return Set{}, err
	}
	var journal struct {
		Dialect string `json:"dialect"`
		Entries []struct {
			Tag  string `json:"tag"`
			When int64  `json:"when"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &journal); err != nil {
		return Set{}, fmt.Errorf("drizzle journal: %w", err)
	}
	if d := journal.Dialect; d != "sqlite" && d != "turso" {
		return Set{}, fmt.Errorf("drizzle dialect %q is not supported, want sqlite or turso", d)
	}
	set := Set{Table: "__drizzle_migrations"}
	for _, e := range journal.Entries {
		m, err := read(filepath.Join(dir, e.Tag+".sql"), e.When)
		if err != nil {
			// Not ErrNotExist, or Load would try the other format.
			return Set{}, fmt.Errorf("drizzle migration: %v", err)
		}
		set.Migrations = append(set.Migrations, m)
	}
	return set, nil
}

var plainName = regexp.MustCompile(`^(\d+)[^/]*\.sql$`)

func loadPlain(dir string) (Set, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return Set{}, err
	}
	set := Set{Table: "__gateway_migrations"}
	for _, f := range files {
		match := plainName.FindStringSubmatch(f.Name())
		if match == nil {
			continue
		}
		version, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return Set{}, err
		}
		m, err := read(filepath.Join(dir, f.Name()), version)
		if err != nil {
			return Set{}, err
		}
		set.Migrations = append(set.Migrations, m)
	}
	slices.SortStableFunc(set.Migrations, func(a, b Migration) int { return cmp.Compare(a.Version, b.Version) })
	return set, nil
}

// Drizzle's separator, used for both formats: splitting on semicolons would
// break triggers.
const separator = "--> statement-breakpoint"

func read(path string, version int64) (Migration, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Migration{}, err
	}
	sum := sha256.Sum256(raw)
	m := Migration{Name: strings.TrimSuffix(filepath.Base(path), ".sql"), Version: version, Hash: hex.EncodeToString(sum[:])}
	for _, sql := range strings.Split(string(raw), separator) {
		if sql = strings.TrimSpace(sql); sql != "" {
			m.Statements = append(m.Statements, sql)
		}
	}
	return m, nil
}
