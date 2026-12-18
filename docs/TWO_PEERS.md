# How a reply travels between servers

Alice signs up on Alpha. Bob follows her from Bravo. Each process has its own signing key, database and local post IDs. WebFinger finds the account, then the receiving server verifies the signature on the incoming ActivityPub request.

```mermaid
sequenceDiagram
    participant A as Alice on Alpha
    participant B as Bob on Bravo
    B->>A: Follow
    A->>B: Accept
    A->>B: Create Note with original post URI
    B->>A: Create Note with inReplyTo pointing to that URI
    B->>A: Same Note delivered to a second inbox
    A->>A: Display one reply under the original post
```

The IDs inside each database can differ. The original post URI is the address both servers know. A local reply is a row in replies. A remote reply is a post with an in_reply_to_uri. The thread endpoint combines them before sorting and pagination. It checks access to both the parent and the incoming Note. The thread count uses the same visibility rule.

The receiving server checks the activity ID and serializes concurrent inserts for a Note URI with a short PostgreSQL transaction lock. A repeated HTTP request can succeed without making a second copy. The lock is released when the transaction ends. No extra queue, paid worker, schema migration or hosted peer is needed for this test.

## Run the test

From the backend checkout, point TEST_DATABASE_URL at a disposable loopback PostgreSQL database whose name starts with splitter_repair. The test role needs CREATEDB. Never use a hosted database. The existing backend CI already provides this service.

```sh
go test -count=1 -v ./tests/peers
```

Check that TestSignedThread passes. It skips when the URL is absent. Two test processes start on temporary loopback ports, run migrations against newly created databases, exchange signed follows and posts, and check the resulting thread via HTTP. The test also covers a followers-only reply, denied access for another viewer, and page boundaries across local and remote replies. It drops only the databases it created.

For an optional browser check, follow [the frontend instructions](https://github.com/EliteGamer007/Splitter-frontend/blob/main/README.md#two-server-browser-check). The two synthetic sessions travel over stdin to the locally selected script.

## Scope

This exercises direct replies to a root post between two Splitter instances. Local nested replies retain their existing parent IDs. Arbitrary remote reply trees, offline delivery guarantees and interoperability with other products are separate concerns. The public deployment still uses a single web service. [See outage recovery, raw observations and limitations](RECOVERY.md).
