# Public delivery monitor

Open Federation as a moderator or administrator. The live panel covers outbound public posts and replies. The older network snapshot below it refreshes manually. Its status also considers policy blocks and reputation, so it can differ from the delivery signal.

## How it runs

1. Apply migration 029 with the [ordered migrator](../migrations/README.md) before opening the dashboard. A trigger records each completed public outbox attempt in an 8,192-slot ring. One upsert runs inside the existing database transaction, including when nobody is looking. Sampling errors emit a database warning. Existing attempts are not backfilled.
2. After enqueue or completion, Go wakes active observers. The first viewer starts an in-process [gRPC service](../internal/monitor/monitor.proto) on a memory transport. No public gRPC port, extra Render service, peer probes or keepalive jobs are needed. Delivery still works without a dashboard.
3. The [aggregate query](../internal/monitor/snapshot.sql) reads the current queue and recent samples. Up to eight viewers share a result per process. The first change after quiet time refreshes immediately. Bursts are grouped to one refresh per second. A 45-second refresh ages quiet data and picks up work done by another process.
4. GET /api/v1/admin/delivery-stream translates protobuf snapshots into authenticated server-sent events. Sessions end after three minutes. Hiding the tab aborts the request. Click Reconnect to start another session. The last disconnect closes the worker.

Sleeping instances cannot observe outages. On wake, normal delivery resumes and the next viewer reads PostgreSQL. Health reflects the last observed delivery, never a guaranteed uptime figure. A rejection degrades health. Two consecutive transport errors, HTTP 408s or 5xx responses within five minutes suggest an outage. A later success marks recovery. Signals older than 15 minutes are stale. Local policy failures count as failed attempts but do not mark a peer down.

## Reading the numbers

- The 24 bars cover the current hour and the preceding 23 hours, subject to ring capacity. Rows can remain stored past the chart window until their slot is reused. Only host, time, duration and outcome are sampled.
- Throughput counts successes in the minute before the snapshot. Latency averages successful claim-to-completion times, including signing and local checks. It excludes time waiting to be claimed.
- Backlog includes leased and scheduled public work. Retrying is a subset. Exhausted attempts and other terminal stops are separate totals across retained outbox rows.
- The display shows up to 16 recent hosts and 12 incidents. No remote status is inferred when no delivery has been attempted.

## Local checks

Use a disposable loopback TEST_DATABASE_URL with a database name starting with splitter_repair_ and permission to create local peer databases. See [two peers](TWO_PEERS.md).

~~~sh
go test -count=1 -v ./internal/handlers -run 'TestDelivery(Stream|Budget)'
go test -count=1 -v ./tests/peers -run 'TestReplyRecovery|TestPeerProcess'
~~~

In the frontend checkout run `npx jest --runInBand DeliveryMonitor`. For protobuf regeneration, run `protoc -I. --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative internal/monitor/monitor.proto` with the Go and Go gRPC plugins installed.

One Windows loopback run with PostgreSQL 18 measured 7.2 ms to the first HTTP frame and 2.0 ms to the first changed frame after a burst. With 8,192 synthetic samples and eight gRPC subscribers, initial delivery took 31.4 ms and the update took 28.5 ms across the group. Each used one shared read. These are individual local observations, excluding hosted network delays, cold starts and browser paint. The two-peer outage test forces backoff expiry and checks for a single visible reply.
