// Package sqlite persists session snapshots and annotations, authentication
// tokens, devices, uploads, objects and references in one SQLite database.
// Store implements the persistence interfaces owned by those capabilities.
//
// This package owns connections, migrations, queries and transaction boundaries.
// app opens and closes the shared Store; business modules own authorization,
// refresh and publication rules.
package sqlite
