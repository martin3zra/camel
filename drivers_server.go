//go:build !camel_sqlite_only

package camel

// Server drivers are linked by default so the CLI works with any dialect. Embedding apps that only
// run SQLite build with -tags camel_sqlite_only to leave them out of the binary.
import (
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/microsoft/go-mssqldb"
)
