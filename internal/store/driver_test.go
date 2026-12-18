package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestSQLiteDriver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "driver.sqlite")
	for step := 0; step < 2; step++ {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if step == 0 {
			var version, source string
			if err := db.QueryRow("SELECT sqlite_version(),sqlite_source_id()").Scan(&version, &source); err != nil {
				t.Fatal(err)
			}
			t.Logf("SQLite %s source %s", version, source)
			if _, err := db.Exec("CREATE TABLE probe (n INTEGER NOT NULL) STRICT; INSERT INTO probe VALUES (9223372036854775807)"); err != nil {
				t.Fatal(err)
			}
		} else {
			var n int64
			if err := db.QueryRow("SELECT n FROM probe").Scan(&n); err != nil || n != 1<<63-1 {
				t.Fatalf("reopen: %d %v", n, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
