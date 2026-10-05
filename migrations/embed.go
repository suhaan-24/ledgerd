// Package migrations embeds the versioned SQL migrations into the binary, so
// the distroless image needs no migration files on disk and the schema version
// always matches the code that was built with it.
package migrations

import "embed"

// FS holds every NNNNNN_name.{up,down}.sql file in this directory.
//
//go:embed *.sql
var FS embed.FS
