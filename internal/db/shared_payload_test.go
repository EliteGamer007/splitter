package db

import (
	"context"
	"os"
	"testing"
)

func TestSharedOutboxPayloads(t *testing.T) {
	pool := migrationTestPool(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	migration := func(file string) string {
		t.Helper()
		b, err := os.ReadFile("../../migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	exec(`CREATE EXTENSION IF NOT EXISTS "uuid-ossp";
 CREATE TABLE outbox_activities(id uuid PRIMARY KEY DEFAULT uuid_generate_v4(), activity_type text NOT NULL,
 payload jsonb NOT NULL,target_inbox text NOT NULL,status text,retry_count int DEFAULT 0,
 created_at timestamptz DEFAULT now(),next_retry_at timestamptz,last_attempt_at timestamptz,last_error text);
 INSERT INTO outbox_activities(activity_type,payload,target_inbox,status,retry_count,last_error)
 SELECT 'Create','{"content":"same"}','https://peer.invalid/'||i,'failed',i,'retry' FROM generate_series(1,10)i;`)
	exec(migration("028_public_outbox.sql"))
	exec(migration("029_delivery_samples.sql"))
	exec("CREATE TABLE expected AS SELECT * FROM outbox_activities")
	exec(migration("030_shared_payloads.sql"))
	exec(`INSERT INTO outbox_activities(activity_type,payload,target_inbox)
 VALUES('Create','{"content":"same"}','other'),('Create','{"content":"different"}','other')`)
	var ok bool
	err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM outbox_payloads)=2 AND
 (SELECT count(*) FROM outbox_activities)=12 AND NOT EXISTS
 (SELECT * FROM expected EXCEPT ALL SELECT * FROM outbox_activities)`).Scan(&ok)
	if err != nil || !ok {
		t.Fatal("delivery round trip", err)
	}
}
