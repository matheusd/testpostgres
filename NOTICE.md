# PostgreSQL test bundle provenance

The test-only runner uses the `io.zonky.test.postgres` PostgreSQL 18.4.0
binary bundles published to Maven Central. The bundle is not part of an
application production binary and is acquired only by the explicit prefetch
operation.

The runner implementation was informed by the MIT-licensed
`fergusstrange/embedded-postgres` v1.34.0 implementation. No upstream source is
copied into this package; this file records the reviewed provenance.

## Bundle notice inventory

Each accepted platform bundle contains PostgreSQL server/client binaries and
the standard PostgreSQL `share/postgresql` extension, catalog, and sample files.
Those contents are distributed under the PostgreSQL Licence, with the upstream
bundle notice retained in the downloaded contents. If a future pinned bundle
adds an extension with a separate notice, its notice must be added here before
updating the manifest.

A downloaded archive is accepted only when its SHA-256 matches the platform
manifest and its remote checksum metadata matches that same pinned digest.
