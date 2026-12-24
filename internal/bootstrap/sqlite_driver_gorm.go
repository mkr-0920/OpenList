//go:build sqlite_cgo_compat || (linux && (mips || mips64 || mips64le || mipsle || loong64)) || (windows && 386)

package bootstrap

import (
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openSQLite(dsn string, newFile bool) gorm.Dialector {
	params := "_busy_timeout=10000&_journal=WAL&_synchronous=NORMAL&_txlock=immediate"
	if newFile {
		params += "&_vacuum=incremental"
	}
	return sqlite.Open(appendSQLiteDSNParams(dsn, params))
}
