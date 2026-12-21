# Database migrations

From the repository root, configure the target database as described in [deployment](../docs/DEPLOYMENT.md). Confirm the database name and host before running `go run ./cmd/migrate`. The server does not apply migrations on startup. Use a disposable database for [peer tests](../docs/TWO_PEERS.md).
