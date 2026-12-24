package bootstrap

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"gorm.io/gorm"
)

func openSQLiteTestFile(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := openSQLiteFile(path, &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return sqliteTestPool(t, db)
}

func sqliteTestPool(t *testing.T, db *gorm.DB) *sql.DB {
	t.Helper()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func execSQLiteTestSQL(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func TestOpenSQLitePragmas(t *testing.T) {
	for _, tc := range []struct {
		name       string
		legacy     bool
		autoVacuum int
	}{
		{name: "new", autoVacuum: 2},
		{name: "legacy without auto-vacuum", legacy: true, autoVacuum: 0},
		{name: "legacy with full auto-vacuum", legacy: true, autoVacuum: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.db")
			if tc.legacy {
				legacy := openSQLiteTestFile(t, path)
				execSQLiteTestSQL(t, legacy,
					"PRAGMA journal_mode=DELETE", fmt.Sprintf("PRAGMA auto_vacuum=%d", tc.autoVacuum), "VACUUM",
					"CREATE TABLE test (id INTEGER PRIMARY KEY)", "INSERT INTO test VALUES (1)")
				if err := legacy.Close(); err != nil {
					t.Fatal(err)
				}
			}
			pool := openSQLiteTestFile(t, path)
			if !tc.legacy {
				execSQLiteTestSQL(t, pool, "CREATE TABLE test (id INTEGER PRIMARY KEY)", "INSERT INTO test VALUES (1)")
			}

			var journalMode string
			if err := pool.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil || journalMode != "wal" {
				t.Fatalf("journal_mode = %q, want wal (err: %v)", journalMode, err)
			}
			for query, want := range map[string]int{
				"PRAGMA auto_vacuum":  tc.autoVacuum,
				"PRAGMA busy_timeout": 10000,
				"PRAGMA synchronous":  1,
				"SELECT id FROM test": 1,
			} {
				var got int
				if err := pool.QueryRow(query).Scan(&got); err != nil || got != want {
					t.Errorf("%s = %d, want %d (err: %v)", query, got, want, err)
				}
			}
		})
	}
}

func TestOpenSQLiteBeginsWriteTransactionImmediately(t *testing.T) {
	pool := openSQLiteTestFile(t, filepath.Join(t.TempDir(), "data.db"))
	execSQLiteTestSQL(t, pool, "CREATE TABLE test (id INTEGER PRIMARY KEY)", "INSERT INTO test VALUES (1)")
	ctx := context.Background()
	probe, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}

	writer, err := pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()

	// No writes have run, but the first transaction should already own the
	// write lock. The second connection can still read in WAL mode.
	var id int
	if err := probe.QueryRowContext(ctx, "SELECT id FROM test").Scan(&id); err != nil || id != 1 {
		t.Fatalf("read while writer active: got %d, err %v", id, err)
	}
	contender, err := probe.BeginTx(ctx, nil)
	if err == nil {
		_ = contender.Rollback()
		t.Fatal("a second write transaction began before the first released the lock")
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	contender, err = probe.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("second write transaction after the first released the lock: %v", err)
	}
	if err := contender.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenSQLiteKeepsSharedMemoryDSN(t *testing.T) {
	db, err := gorm.Open(openSQLite("file::memory:?cache=shared", false), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool := sqliteTestPool(t, db)
	ctx := context.Background()
	first, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := first.ExecContext(ctx, "CREATE TABLE shared (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.ExecContext(ctx, "INSERT INTO shared VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	var id int
	if err := pool.QueryRow("SELECT id FROM shared").Scan(&id); err != nil || id != 1 {
		t.Fatalf("second connection read: got %d, err %v", id, err)
	}
}
