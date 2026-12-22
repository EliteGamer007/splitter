# Shared federation payloads

Migration 030 keeps the existing outbox_activities name as a writable view. Each outbox_deliveries row owns an ID, recipient, lease, timestamps, retry state and source references. outbox_payloads stores the original JSONB. The hash index accelerates lookup. Full comparisons determine identity, including JSONB numeric formatting. The default read-committed write path serializes matching inserts using a transaction lock.

The view supports the existing INSERT ... RETURNING, UPDATE of delivery metadata and FOR UPDATE SKIP LOCKED operations. Payloads are immutable. Future foreign keys and delivery indexes belong on outbox_deliveries. The delivery monitor remains attached to the physical status column. No job starts sending old deliveries.

## Deployment

Use the [ordered migrator](../migrations/README.md) with a direct connection and LF checkout. Prerequisites 028 and 029 add nullable source references and the bounded monitor. On older instances verify the ledger before deployment. Never mark unrelated migrations applied.

Allow temporary room for both representations. Run at low traffic. Within a single transaction the migration copies records, builds indexes and compares every ID and all metadata under a write lock. A mismatch, dependency, lock timeout or SQL error rolls back the entire transaction. Retry only after confirming the ledger and investigating the cause. Avoid mixing active writers with the swap.

After commit verify delivery counts and retry totals against the original. Measure physical storage with pg_total_relation_size for both new tables. The view has no heap. Rolling back the web release does not require reversing the schema. To export the old layout, select all columns by name from the view. Keep exports private because payloads may contain sensitive content.

Run TestSharedOutboxPayloads and the two-peer [recovery tests](RECOVERY.md) against disposable PostgreSQL before release.
