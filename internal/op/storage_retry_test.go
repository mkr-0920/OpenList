package op

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestStorageSaveRetriesSQLiteWriterContention(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "storage.db") + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(0)&_txlock=immediate"
	testDB, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := testDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	originalDB := db.GetDb()
	db.Init(testDB)
	defer db.Init(originalDB)

	storage := model.Storage{MountPath: "/credential-save", Addition: `{"refresh_token":"old"}`}
	if err := db.CreateStorage(&storage); err != nil {
		t.Fatal(err)
	}
	writer, err := pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()

	// Release the real write lock after the first update fails, without relying
	// on timers deciding which write will get the lock.
	var firstErr, rollbackErr error
	if err := testDB.Callback().Update().After("gorm:commit_or_rollback_transaction").
		Register("test:release_writer", func(tx *gorm.DB) {
			if firstErr == nil {
				firstErr = tx.Error
				rollbackErr = writer.Rollback()
			}
		}); err != nil {
		t.Fatal(err)
	}

	storage.Addition = `{"refresh_token":"rotated"}`
	if err := updateStorageWithRetry(&storage); err != nil {
		t.Fatal(err)
	}
	if firstErr == nil || !strings.Contains(firstErr.Error(), "SQLITE_BUSY") || rollbackErr != nil {
		t.Fatalf("first save should fail with SQLITE_BUSY; save error %v, rollback error %v", firstErr, rollbackErr)
	}
	got, err := db.GetStorageById(storage.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Addition != storage.Addition {
		t.Fatalf("persisted addition = %q, want %q", got.Addition, storage.Addition)
	}
}
