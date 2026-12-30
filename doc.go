// Package testpostgres runs a child command against either an externally
// managed PostgreSQL 18 database or a temporary loopback-only PostgreSQL 18.4
// server extracted from a verified pinned artifact.
//
// Run makes the distinction explicit: RunnerConfig.DatabaseURL selects the
// external-server path and is validated before the child starts. If it is
// empty, Run requires an already cached artifact, refuses root execution,
// creates a private temporary root, starts PostgreSQL with generated
// credentials, passes TESTPOSTGRES_DATABASE_URL to the child, and removes the
// temporary root on exit. Prefetch is the only network-enabled artifact path.
//
// The package also provides NewSchema for creating and cleaning a unique
// schema on any caller-supplied *sql.DB. Schema helpers do not migrate or
// otherwise assume an application-specific schema.
package testpostgres
