# Running the Go tests

Run commands from the backend root. Start with the [CI workflow](../.github/workflows/backend-ci.yml) for the supported Go and PostgreSQL versions.

| Scope | Location | Command |
| --- | --- | --- |
| Package behavior | Tests beside Go code in cmd and internal | `go test -p 1 ./cmd/... ./internal/...` |
| Unit and integration suites | unit, integration, db and related packages | `go test -p 1 ./tests/...` |
| Two signed peers | peers | `go test -count=1 -v ./tests/peers` |
| Full suite | All of the above | `make test` |

Database tests require a disposable loopback PostgreSQL database with a name beginning with `splitter_repair`. Set `TEST_DATABASE_URL` explicitly. Peer tests need a role with CREATEDB. A skip is not a passing database check. See [two-peer setup](../docs/TWO_PEERS.md) and the [recovery experiment](../docs/RECOVERY.md).

The scripts directory holds optional PowerShell checks for local development. The federation scripts expect two already running local instances and create test data. Run them only against disposable databases. Generated logs belong under tests/results or .cache. The [older testing guides](../docs/testing/01_UNIT_TESTING.md) provide background.
