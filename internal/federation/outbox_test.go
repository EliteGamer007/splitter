package federation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"splitter/internal/db"
)

func TestDeliveryLeaseAndWithdrawal(t *testing.T) {
	pool := keyStoreFixture(t)
	old := db.DB
	db.DB = pool
	t.Cleanup(func() { db.DB = old })
	ctx := context.Background()
	// No endpoints are contacted. A withdrawn source must stop before HTTP.
	_, err := pool.Exec(ctx, `INSERT INTO users(username,email,instance_domain,did,display_name,public_key)
 VALUES('tester','tester@example.invalid','test.local','did:tester','Tester','');
 INSERT INTO posts(id,author_did,content,visibility) VALUES('20000000-0000-4000-8000-000000000001','did:tester','hello','public');
 INSERT INTO outbox_activities(activity_type,payload,target_inbox,status,next_retry_at,source_post_id)
 VALUES('Create','{"object":{"content":"hello"}}','https://example.invalid/inbox','pending',now(),'20000000-0000-4000-8000-000000000001'),
 ('Create','{}','https://example.invalid/inbox','pending',now(),NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	first, err := claim(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := first.stillPublic(ctx); err != nil || !ok {
		t.Fatal("missing initial public source", err)
	}
	if _, err = claim(ctx, true); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("competing worker claimed active lease or legacy row", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE outbox_activities SET next_retry_at=now() WHERE source_post_id IS NOT NULL;UPDATE posts SET visibility='followers'`); err != nil {
		t.Fatal(err)
	}
	second, err := claim(ctx, true)
	if err != nil || first.id != second.id {
		t.Fatal("lease not recovered", err)
	}
	if err = first.send(ctx); err == nil || err.Error() != "delivery lease superseded" {
		t.Fatal("stale completion accepted", err)
	}
	if err = second.send(ctx); err == nil {
		t.Fatal("restricted delivery succeeded")
	}
	var terminal bool
	err = pool.QueryRow(ctx, `SELECT status='failed' AND next_retry_at IS NULL AND retry_count=1 FROM outbox_activities WHERE id=$1`, first.id).Scan(&terminal)
	if err != nil || !terminal {
		t.Fatal("withdrawn message not stopped", err)
	}
}

func TestDeliveryStatusPolicy(t *testing.T) {
	for _, code := range []int{408, 425, 429, 500, 502, 503, 504} {
		if !transientStatus(code) {
			t.Errorf("did not retry %d", code)
		}
	}
	for _, code := range []int{301, 400, 401, 403, 404, 410, 422} {
		if transientStatus(code) {
			t.Errorf("retried %d", code)
		}
	}
}
