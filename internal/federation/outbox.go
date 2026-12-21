package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"splitter/internal/db"
	"splitter/internal/monitor"
)

type delivery struct {
	id, inbox string
	body      []byte
	failures  int
	lease     time.Time
	public    bool
}

// Each UPDATE claims just one row. QueryRow.Scan releases its connection
// before any DNS or HTTP work. A crash makes the lease eligible again.
func claim(ctx context.Context, publicOnly bool) (delivery, error) {
	var d delivery
	maxAttempts, _, _ := currentDeliveryPolicy()
	err := db.GetDB().QueryRow(ctx, `
 WITH candidate AS (
 SELECT id FROM outbox_activities
 WHERE status IN ('pending','failed') AND next_retry_at<=now()
 AND retry_count < $1 AND (NOT $2 OR source_post_id IS NOT NULL)
 ORDER BY next_retry_at,created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED
 )
 UPDATE outbox_activities o SET next_retry_at=now()+interval '30 seconds',last_attempt_at=now()
 FROM candidate c WHERE o.id=c.id
 RETURNING o.id::text,o.target_inbox,o.payload,o.retry_count,o.next_retry_at,o.source_post_id IS NOT NULL`,
		maxAttempts, publicOnly).Scan(&d.id, &d.inbox, &d.body, &d.failures, &d.lease, &d.public)
	return d, err
}

// Never replay an old snapshot once the author has changed or withdrawn it.
func (d delivery) stillPublic(ctx context.Context) (bool, error) {
	var ok bool
	err := db.GetDB().QueryRow(ctx, `SELECT EXISTS(
 SELECT 1 FROM outbox_activities o JOIN posts p ON p.id=o.source_post_id
 LEFT JOIN replies r ON r.id=o.source_reply_id AND r.post_id=p.id
 JOIN users u ON u.did=COALESCE(r.author_did,p.author_did)
 WHERE o.id=$1 AND o.next_retry_at=$2 AND p.visibility='public' AND p.deleted_at IS NULL
 AND (p.expires_at IS NULL OR p.expires_at>now()) AND NOT u.is_suspended
 AND (o.source_reply_id IS NULL OR (r.id IS NOT NULL AND r.deleted_at IS NULL))
 AND COALESCE(r.content,p.content)=o.payload#>>'{object,content}')`, d.id, d.lease).Scan(&ok)
	return ok, err
}

func transientStatus(code int) bool {
	return code == 408 || code == 425 || code == 429 || code >= 500 && code < 600
}

func (d delivery) attempt(ctx context.Context) (retry bool, err error) {
	if d.public {
		ok, err := d.stillPublic(ctx)
		if err != nil {
			return true, errors.New("cannot check current visibility")
		}
		if !ok {
			return false, errors.New("source no longer public or unchanged")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.inbox, bytes.NewReader(d.body))
	if err != nil || validateRemoteURL(req.URL) != nil {
		return false, errors.New("invalid inbox")
	}
	domain := extractDomainFromURI(d.inbox)
	var blocked bool
	if err = db.GetDB().QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM blocked_domains WHERE domain=$1 OR domain=$2)`, domain, req.URL.Hostname()).Scan(&blocked); err != nil {
		return true, errors.New("cannot check domain policy")
	}
	if blocked {
		return false, errors.New("blocked domain")
	}
	var activity Activity
	if json.Unmarshal(d.body, &activity) != nil || activity.Actor == "" {
		return false, errors.New("invalid outbound activity")
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Accept", "application/activity+json")
	key := GetInstancePrivateKey()
	if key == nil || SignRequest(req, key, activity.Actor+"#main-key") != nil {
		return true, errors.New("signing unavailable")
	}
	resp, err := NewHTTPClient(10 * time.Second).Do(req)
	if err != nil {
		return true, errors.New("inbox request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, nil
	}
	return transientStatus(resp.StatusCode), fmt.Errorf("inbox HTTP %d", resp.StatusCode)
}

func (d delivery) send(ctx context.Context) error {
	attemptCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	retry, sendErr := d.attempt(attemptCtx)
	cancel()
	maxAttempts, _, _ := currentDeliveryPolicy()
	status := "sent"
	var detail, delay any
	if sendErr != nil {
		status = "failed"
		d.failures++
		detail = sendErr.Error()
		if retry && d.failures < maxAttempts {
			delay = formatBackoffInterval(calculateRetryDelay(d.failures))
		} else if retry {
			detail = "attempts exhausted: " + sendErr.Error()
		}
	}
	// A late response must never overwrite a newer lease or successful send.
	finish, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	tag, err := db.GetDB().Exec(finish, `UPDATE outbox_activities
 SET status=$3,retry_count=$4,last_error=$5,next_retry_at=now()+$6::interval
 WHERE id=$1 AND next_retry_at=$2 AND status IN ('pending','failed')`, d.id, d.lease, status, d.failures, detail, delay)
	if err != nil {
		return fmt.Errorf("save delivery outcome: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("delivery lease superseded")
	}
	if d.public {
		monitor.Changed()
	}
	return sendErr
}

func RetryOutboxBatch(ctx context.Context, size int) (int, int, error) {
	return drain(ctx, size, false)
}

func drain(ctx context.Context, size int, publicOnly bool) (int, int, error) {
	if size <= 0 || size > 50 {
		size = 25
	}
	failed := 0
	for i := 0; i < size; i++ {
		row, err := claim(ctx, publicOnly)
		if errors.Is(err, pgx.ErrNoRows) {
			return i, failed, nil
		}
		if err != nil {
			return i, failed, err
		}
		if err = row.send(ctx); err != nil {
			failed++
			log.Printf("[outbox] %s: %v", row.id, err)
		}
	}
	return size, failed, nil
}

// One coalesced signal per web process. PostgreSQL, not this channel, holds
// the work. A cold start checks outstanding public rows even after a crash.
var publicWake = make(chan struct{}, 1)

func WakePublicDelivery() {
	monitor.Changed()
	select {
	case publicWake <- struct{}{}:
	default:
	}
}

// StartPublicDelivery runs a single bounded sender. No polling when idle,
// no calls to keep sleeping services awake, no replay of legacy DMs.
func StartPublicDelivery(ctx context.Context) {
	go func() {
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-publicWake:
			case <-timer.C:
			}
			batch, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, _, err := drain(batch, 8, true)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil && !errors.Is(err, context.DeadlineExceeded) {
				log.Printf("[outbox] batch: %v", err)
			}
			var seconds *float64
			lookup, done := context.WithTimeout(ctx, 3*time.Second)
			err = db.GetDB().QueryRow(lookup, `SELECT extract(epoch FROM min(next_retry_at)-now())::float8
   FROM outbox_activities WHERE source_post_id IS NOT NULL AND status IN ('pending','failed')
   AND next_retry_at IS NOT NULL AND retry_count<$1`, attemptLimit()).Scan(&seconds)
			done()
			timer.Stop()
			if err != nil {
				timer.Reset(time.Minute)
			} else if seconds != nil {
				timer.Reset(max(100*time.Millisecond, time.Duration(*seconds*float64(time.Second))))
			}
		}
	}()
}
func attemptLimit() int { n, _, _ := currentDeliveryPolicy(); return n }
