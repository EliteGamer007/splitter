# What happens if the sender crashes after “Reply”?

[Watch the 72-second replay](https://splitter-social.vercel.app/outage) · [Raw results](recovery-trials.json) · [Failure harness](../tests/peers/recovery_test.go) · [Implementation](../internal/federation/outbox.go)

Alice publishes on Alpha. Bob replies from Bravo. Bravo returns HTTP 201 and then crashes. Alice can still be missing Bob's reply even after both servers come back online. The earlier code committed the reply and **then** started a goroutine to record delivery. If the process died in that gap, the retry worker had nothing to retry.

The [change](https://github.com/EliteGamer007/splitter/commit/825a570) stores the public reply, thread counters and delivery records in one PostgreSQL transaction. An error writing the queue rolls the transaction back. A successful response means local acceptance. The other server may still be offline.

```mermaid
sequenceDiagram
    participant B as Bravo
    participant DB as Bravo's PostgreSQL
    participant A as Alpha
    B->>DB: Commit reply and addressed outbox entries together
    Note over B: 201 returned, then restart
    B->>DB: Claim a due delivery for 30 seconds
    B->>A: Signed Create with stable Note URI
    A--xB: Response lost after Alpha commits
    B->>A: Retry the same activity with a fresh signature
    A-->>B: Already stored, return success
    B->>DB: Mark this delivery sent
```

## Measured on two local processes

We ran 20 trials for each of three faults on each revision. Each trial checked the original author's thread through the API. **The target was fewer lost replies.** The timing comparison alone cannot establish that one implementation is faster.

| Fault | Revision | Missing | Extra copies | Outage range (ms) | Median / p95 after recovery (ms) |
|---|---|---:|---:|---:|---:|
| 503 | [1407296](https://github.com/EliteGamer007/splitter/tree/1407296) | 0/20 | 0 | 26.9–181.3 | 20.54 / 75.18 |
| 503 | [825a570](https://github.com/EliteGamer007/splitter/tree/825a570) | 0/20 | 0 | 20.4–382.0 | 20.46 / 34.95 |
| 503 + sender crash | 1407296 | 8/20 | 0 | 241.8–578.8 | 16.81 / 46.87 (12 successes) |
| 503 + sender crash | 825a570 | 0/20 | 0 | 258.9–370.7 | 24.15 / 31.17 |
| Lost acknowledgement | Both | 0/40 | 0 | Already visible | Replay checked separately |

**How the fault works.** A test-only table lock blocks the outbox insert. On the old code the reply can commit and return 201 while delivery is still blocked. On the new code the harness must release the lock for the write to commit. Both senders are then killed after 201 and restarted against their own databases. A blocked query on the old revision can sometimes finish in PostgreSQL after the process dies. Expect the exact failure count to vary. These deliberately induced faults say nothing about how frequently a production crash occurs.

**Timing.** The harness advances the retry deadline in its disposable database, restores the inbox, runs a retry batch, then fetches the thread. Nearest-rank p50 and p95 cover that interval for successes only. Missing observations have null recovery time. Lost acknowledgements are measured as replay time because the original write is already visible. Network distance, production backoff and cold starts are outside this measurement. Windows amd64, Go 1.26.10, PostgreSQL 18.1 and Node 22.17.0. Raw durations are microseconds.

## Reproduce

From a full clone with both revisions, use Go, Node, Git, tar and a local PostgreSQL role with CREATEDB. Replace the example local connection as needed. Never use the hosted database. The harness creates and removes only its own disposable peer databases. Run the first command for a quick correctness check. The second reconstructs both product revisions from Git and supplies the same fault harness to each.

```sh
export TEST_DATABASE_URL='postgres://localhost/splitter_repair_local?sslmode=disable'
go test -count=1 -v ./tests/peers
node scripts/measure-recovery.mjs 1407296 825a570 20 > trials.json
```

## Trade-offs and limits

- The web process wakes once at startup and after a commit, then sleeps until the next due public delivery. No permanent extra worker or keep-alive traffic. A sleeping host delays work until it wakes.
- One sender processes at most eight claims per batch with a 20-second context. PostgreSQL releases its connection before HTTP. A lease expires after 30 seconds. A late completion must still own the same lease. A crash can cause another request. The receiver checks activity IDs and serializes insertion by canonical Note URI.
- Retry delay starts at 15 seconds, doubles and caps at one hour. The default limit is six failed attempts. Network failures, 408, 425, 429 and 5xx can retry. Other unsuccessful HTTP statuses stop. The federation inspector separates scheduled deliveries from stopped ones. A deleted, expired, restricted or changed source is skipped at send time.
- The measured revision limited public fan-out to 50 inboxes. The follow-up change splits all distinct known public destinations into inserts of up to 50 each, under the same soft storage budget. The result covers known destinations and direct replies to root posts. It does not establish exactly-once transport, unrestricted scale, arbitrary reply depth, delivery to undiscovered peers or recovery of private messages via this worker.
- [Encrypted message recovery](https://github.com/EliteGamer007/Splitter-frontend/blob/main/docs/BROWSER_RECOVERY.md) is a separate browser test. The public site uses one active API. The outage walkthrough illustrates the local test with sample data.

## Deploying safely

Apply additive migration 028 with the existing migration command before switching the primary web process. The nullable columns leave old data intact. Existing private and historical activities are excluded from the new web sender. The previous application can read the upgraded schema. If rolled back, leave the new rows and columns in place until a compatible sender resumes. Avoid running an older standalone worker against this queue.

