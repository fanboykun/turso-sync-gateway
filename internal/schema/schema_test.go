package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDrizzle(t *testing.T) {
	set, err := Load(folder(t, map[string]string{
		"meta/_journal.json": `{"version":"7","dialect":"sqlite","entries":[{"idx":0,"when":100,"tag":"0000_a"},{"idx":1,"when":200,"tag":"0001_b"}]}`,
		"0000_a.sql":         "CREATE TABLE a (x);\n--> statement-breakpoint\nCREATE INDEX i ON a (x);",
		"0001_b.sql":         "ALTER TABLE a ADD y",
		"0002_unlisted.sql":  "DROP TABLE a",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if set.Table != "__drizzle_migrations" || set.Latest() != 200 || len(set.Migrations) != 2 || len(set.Migrations[0].Statements) != 2 {
		t.Fatalf("%+v", set)
	}
	// Drizzle stores the SHA-256 of the file.
	sum := sha256.Sum256([]byte("ALTER TABLE a ADD y"))
	if got := set.Migrations[1].Hash; got != hex.EncodeToString(sum[:]) {
		t.Fatal(got)
	}
}

func TestPlainFilesAreOrderedByNumber(t *testing.T) {
	set, err := Load(folder(t, map[string]string{"10_c.sql": "C", "2_b.sql": "B", "001_a.sql": "A", "notes.txt": "", "seed.sql": "S"}))
	if err != nil || len(set.Migrations) != 3 || set.Migrations[1].Name != "2_b" || set.Latest() != 10 {
		t.Fatalf("%+v, %v", set, err)
	}
}

func TestInvalid(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"empty":         {},
		"same number":   {"1_a.sql": "A", "1_b.sql": "B"},
		"no statements": {"1_a.sql": " "},
		"missing file":  {"meta/_journal.json": `{"dialect":"sqlite","entries":[{"when":1,"tag":"x"}]}`, "1_a.sql": "A"},
		"other dialect": {"meta/_journal.json": `{"dialect":"postgresql","entries":[]}`},
		"bad journal":   {"meta/_journal.json": `{`},
	} {
		if set, err := Load(folder(t, files)); err == nil {
			t.Errorf("%s: loaded %+v", name, set)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing folder loaded")
	}
}
