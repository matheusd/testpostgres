# testpostgres

`github.com/matheusd/testpostgres` is a standalone Go package and command for running
tests against PostgreSQL 18.4 without requiring a system PostgreSQL install.

It supports two explicit modes:

- **External database:** set `TESTPOSTGRES_DATABASE_URL`. The URL is validated,
  the server is pinged, and PostgreSQL 18 with UTF-8 is required. No local
  server is started.
- **Owned disposable database:** leave the URL unset. The runner uses an
  already cached, checksum-verified platform artifact, refuses root execution,
  creates a private temporary data root, listens only on loopback, starts a
  temporary server, and removes the root during cleanup.

The runner never downloads during an ordinary run. Downloading is explicit via
`Prefetch` or the CLI `prefetch` subcommand.

## Package usage

```go
package main

import (
    "context"
    "log"

    "github.com/matheusd/testpostgres"
)

func main() {
    err := testpostgres.Run(context.Background(), testpostgres.RunnerConfig{
        CacheDir: testpostgres.DefaultArtifactCache(),
        Child:    []string{"go", "test", "./..."},
    })
    if err != nil {
        log.Fatal(err)
    }
}
```

The child receives the selected database URL as `TESTPOSTGRES_DATABASE_URL`.
For external mode, callers can set `RunnerConfig.DatabaseURL` directly; when it
is empty, `Run` reads `TESTPOSTGRES_DATABASE_URL`.

To prefetch the pinned artifact explicitly:

```go
artifact, err := testpostgres.CurrentArtifact()
if err != nil { /* handle error */ }
_, err = testpostgres.Prefetch(context.Background(), testpostgres.PrefetchOptions{
    CacheDir: testpostgres.DefaultArtifactCache(),
    Artifact: artifact,
})
```

## Schema isolation

`NewSchema` creates a unique schema on a caller-supplied `*sql.DB`:

```go
schema, err := testpostgres.NewSchema(ctx, db, "my_test")
if err != nil { /* handle error */ }
defer schema.Drop(ctx)

if err := schema.SetSearchPath(ctx, db); err != nil { /* handle error */ }
```

Use a transaction as the setter when the search path should be local to that
transaction. The helper only creates and drops the schema; migrations and
application-specific setup remain the caller's responsibility.

## CLI

Prefetch once, explicitly:

```sh
go run ./cmd/testpostgres prefetch
```

Run a command with the owned disposable server:

```sh
go run ./cmd/testpostgres -- go test ./...
```

Use an external server instead:

```sh
TESTPOSTGRES_DATABASE_URL='postgres://user:password@127.0.0.1/db?sslmode=disable' \
  go run ./cmd/testpostgres -- go test ./...
```

`TESTPOSTGRES_ARTIFACT_CACHE` selects the default verified artifact cache.
`RunnerConfig.CacheDir` and the CLI `-cache` flag take precedence when set.

## Verification

```sh
CGO_ENABLED=0 go test ./...
```

The focused tests build archive fixtures in memory or temporary directories;
they do not require network access or a running PostgreSQL server.
