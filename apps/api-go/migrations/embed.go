// Package migrations embeds the schema migrations in the binary, so the image needs no files
// beside it.
//
// The .sql files here are byte-for-byte copies of apps/api/migrations/, which stay the source
// until the cutover (docs/go-migration.md G9): //go:embed cannot reach outside this module's
// directory or follow a symlink, so the files are copied rather than linked.
// TestCopiesMatchNode fails as soon as the two directories differ, so a migration added on the
// Node side cannot be missed here. After adding one there, run `go generate ./migrations`.
// Migrations are forward-only: never edit a file that is committed, add a new one.
package migrations

import "embed"

//go:generate sh -c "cp ../../api/migrations/*.sql ."

// FS holds every migration, named <timestamp>_<name>.sql.
//
//go:embed *.sql
var FS embed.FS
