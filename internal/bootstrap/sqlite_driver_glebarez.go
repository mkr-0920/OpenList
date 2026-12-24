//go:build !sqlite_cgo_compat && !(linux && (mips || mips64 || mips64le || mipsle || loong64)) && !(windows && 386)

package bootstrap

import (
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func openSQLite(dsn string, newFile bool) gorm.Dialector {
	params := "_pragma=busy_timeout(10000)"
	if newFile {
		// Set auto_vacuum before WAL initializes the database file.
		params += "&_pragma=auto_vacuum(incremental)"
	}
	params += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	return sqlite.Open(appendSQLiteDSNParams(dsn, params))
}
