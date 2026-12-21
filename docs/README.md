# Splitter backend guide

Start with the [walkthrough](DEMO.md), then [run two local peers](TWO_PEERS.md) or inspect the [outage recovery results](RECOVERY.md).

See the [public delivery monitor](DELIVERY_MONITOR.md) for live queue and peer diagnostics.

## Follow a request

| Boundary | Implementation |
| --- | --- |
| Browser to API | The [Echo router](../internal/server/router.go) maps REST-style HTTP requests under /api/v1 to handlers. |
| Within one instance | Handlers call Go functions directly. Repositories use pgx to access PostgreSQL. |
| Between instances | WebFinger handles discovery. Signed ActivityPub HTTP requests deliver activities to peer inboxes. |
| Delayed delivery | The [server](../cmd/server/main.go) runs the [public outbox](../internal/federation/outbox.go). Database state lets delivery resume after an outage. The [standalone worker](../cmd/worker/main.go) also uses the database directly. |

## Reference

- [Deploy](DEPLOYMENT.md) · [Operations](OPS.md) · [Troubleshooting](TROUBLESHOOTING.md)
- [Tests](../tests/README.md) · [Repair status](REPAIR_STATUS.md) · [Security](../SECURITY.md)
- [Contributing](CONTRIBUTING.md) · [Coding standards](CODING_STANDARDS.md) · [Code of conduct](CODE_OF_CONDUCT.md)
- [Endpoints](API_ENDPOINTS.md) · [OpenAPI](openapi.yaml) · [API collection](SPLITTER_API.json) · [Database schema](DATABASE_SCHEMA.md)

Use the router and [migrations](../migrations/) to verify older examples. [Design diagrams](diagrams/) and [past reports](history/) describe earlier stages of the project.
