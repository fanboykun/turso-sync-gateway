package sqlguard

import (
	"errors"
	"strings"
	"testing"
)

func TestAllowed(t *testing.T) {
	for _, sql := range []string{
		"",
		"  -- just a comment",
		"SELECT 1",
		"select * from t where a = 'VACUUM INTO x; ATTACH y'",
		`SELECT "vacuum", [attach], ` + "`pragma`" + ` FROM t`,
		"WITH a AS (SELECT 1) INSERT INTO t SELECT * FROM a",
		"BEGIN IMMEDIATE", "BEGIN CONCURRENT", "COMMIT", "END", "ROLLBACK TO x", "SAVEPOINT x",
		"CREATE TABLE IF NOT EXISTS turso_sync_last_change_id (client_id TEXT PRIMARY KEY, pull_gen INTEGER, change_id INTEGER)",
		"INSERT INTO turso_sync_last_change_id(client_id, pull_gen, change_id) VALUES (?, ?, ?) ON CONFLICT(client_id) DO UPDATE SET pull_gen=excluded.pull_gen",
		"PRAGMA user_version = 3", "PRAGMA application_id = -7", "PRAGMA main.table_info(t)", "PRAGMA journal_mode",
		"CREATE UNIQUE INDEX i ON t(a)",
		"CREATE TRIGGER g AFTER INSERT ON t BEGIN UPDATE t SET a = CASE WHEN 1 THEN 2 END; DELETE FROM u; END;",
		"ALTER TABLE t ADD COLUMN vacuum TEXT",
		"SELECT 'it''s; fine', :a, @b, $c, $n::x, ?1",
		"SELECT data->>'$.a' FROM t /* unterminated",
		"EXPLAIN QUERY PLAN SELECT 1",
		"INSERT INTO t VALUES ('héllo 🎉')",
	} {
		if err := Check(sql); err != nil {
			t.Errorf("Check(%q) = %v, want allowed", sql, err)
		}
	}
}

func TestRefused(t *testing.T) {
	for _, sql := range []string{
		"VACUUM", "VACUUM INTO '/tmp/x'", "vAcUuM into '/tmp/x'",
		"  \t\n/* hi */ -- there\n VACUUM INTO '/tmp/x'",
		"/* a /* b */ VACUUM",
		"/**/VACUUM", "/***/VACUUM",
		"SELECT 1; VACUUM INTO '/tmp/x'", ";;VACUUM",
		"-- SELECT\r VACUUM\nATTACH 'x' AS y",
		"EXPLAIN VACUUM",
		"ATTACH DATABASE 'x' AS y", "DETACH y",
		"CREATE VIRTUAL TABLE c USING csv(filename='/etc/passwd')",
		"CREATE TEMP TABLE t(x)", "CREATE /**/ VIRTUAL TABLE c USING x",
		"PRAGMA database_list", "PRAGMA main.database_list", "PRAGMA journal_mode = 'mvcc'",
		"PRAGMA wal_checkpoint(TRUNCATE)", "PRAGMA foreign_keys = ON", "PRAGMA writable_schema=1",
		`PRAGMA "database_list"`, "PRAGMA",
		"SELECT * FROM pragma_database_list", `SELECT * FROM "PRAGMA_database_list"`,
		"SELECT * FROM 'pragma_database_list'", "SELECT * FROM [pragma_database_list]",
		"SELECT $a('), 1; VACUUM INTO '/tmp/x' --'",
		"SELECT 'unterminated", "SELECT [unterminated", `SELECT "unterminated`,
		"\ufeffVACUUM", "\x00VACUUM", "\vVACUUM", "\u00a0VACUUM",
		"(VACUUM)", "'SELECT' VACUUM", "SOMETHING NEW",
	} {
		err := Check(sql)
		var refused *RefusedError
		if !errors.As(err, &refused) {
			t.Errorf("Check(%q) = %v, want refused", sql, err)
		}
	}
}

func TestCheckSync(t *testing.T) {
	for _, sql := range []string{
		"BEGIN IMMEDIATE", "COMMIT", "ROLLBACK;",
		"SELECT pull_gen, change_id FROM turso_sync_last_change_id WHERE client_id = ?",
		"CREATE TABLE IF NOT EXISTS turso_sync_last_change_id (client_id TEXT PRIMARY KEY, pull_gen INTEGER, change_id INTEGER)",
		"INSERT INTO turso_sync_last_change_id(client_id, pull_gen, change_id) VALUES (?, ?, ?) ON CONFLICT(client_id) DO UPDATE SET pull_gen=excluded.pull_gen",
		`INSERT INTO "main"."or;ders" ("id") VALUES (?)`, "UPDATE `t` SET a = ? WHERE id = ?", "DELETE FROM t WHERE id = ?",
		"-- note\nALTER TABLE t ADD COLUMN x TEXT", "CREATE UNIQUE INDEX IF NOT EXISTS i ON t(a)", "DROP INDEX IF EXISTS i",
	} {
		if err := CheckSync(sql); err != nil {
			t.Errorf("CheckSync(%q) = %v, want allowed", sql, err)
		}
	}
	for _, sql := range []string{
		"", "SELECT 1", "SELECT pull_gen, change_id FROM t", "DELETE FROM t", "DROP TABLE t", "DROP INDEX i; COMMIT",
		"CREATE TRIGGER g AFTER INSERT ON t BEGIN SELECT 1; END", "CREATE VIEW v AS SELECT 1", "CREATE TEMP TABLE t(x)",
		"CREATE TABLE t AS SELECT 1", "ALTER TABLE t DROP COLUMN x", "ALTER TABLE t RENAME TO u", "PRAGMA user_version = 1",
		"VACUUM INTO '/x'", "COMMIT; VACUUM INTO '/x'", "INSERT INTO t (a) VALUES (load_extension('x'))", `"BEGIN" IMMEDIATE`,
		"WITH a AS (SELECT 1) INSERT INTO t SELECT * FROM a", "BEGIN IMMEDIATE x",
	} {
		if err := CheckSync(sql); err == nil {
			t.Errorf("CheckSync(%q) allowed", sql)
		}
	}
}

func FuzzCheck(f *testing.F) {
	f.Add("SELECT 1; VACUUM")
	f.Add("$a(';'")
	f.Fuzz(func(t *testing.T, sql string) {
		if strings.TrimSpace(sql) != "" && CheckSync(sql) == nil && Check(sql) != nil {
			t.Fatalf("%q passes the stricter check only", sql)
		}
		if Check(sql) != nil {
			return
		}
		// Prefixing something harmless must never hide a refused statement.
		if Check("SELECT 1;"+sql) != nil {
			t.Fatalf("%q allowed alone but not after a statement", sql)
		}
		if Check("VACUUM;"+sql) == nil {
			t.Fatalf("%q hid a leading VACUUM", sql)
		}
	})
}
