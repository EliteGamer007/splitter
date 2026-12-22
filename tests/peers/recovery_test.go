package peers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"splitter/internal/federation"
	"splitter/internal/models"
	"splitter/tests/testdb"
)

// serveControlled is compiled only into the local test child. The production
// HTTP handlers still perform all signature, persistence and visibility checks.
func serveControlled(addr string, app http.Handler) error {
	var fault atomic.Value
	return http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			switch r.URL.Path {
			case "/api/v1/test/drain":
				_, _, err := federation.RetryOutboxBatch(r.Context(), 10)
				if err != nil {
					http.Error(w, err.Error(), 500)
				}
				return
			case "/api/v1/test/offline", "/api/v1/test/healthy", "/api/v1/test/drop-ack":
				fault.Store(r.URL.Path)
				return
			}
			if strings.HasSuffix(r.URL.Path, "inbox") {
				switch fault.Load() {
				case "/api/v1/test/offline":
					http.Error(w, "temporary outage", http.StatusServiceUnavailable)
					return
				case "/api/v1/test/drop-ack":
					// Let the real inbox commit before breaking the HTTP response.
					rec := httptest.NewRecorder()
					app.ServeHTTP(rec, r)
					if rec.Code >= 200 && rec.Code < 300 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(rec.Code)
					return
				}
			}
		}
		app.ServeHTTP(w, r)
	}))
}

func (p peer) control(t *testing.T, action string) {
	p.api(t, "", "/test/"+action, struct{}{}, http.StatusOK, nil)
}

// A table lock blocks only the enqueue. If the reply has been committed
// separately we can see it (and receive HTTP 201) before releasing this lock.
// Otherwise release the lock to allow a single atomic commit. In both cases
// terminate the sender after the client sees 201 and before any HTTP delivery.
func (p peer) crashAfterSave(t *testing.T, token, parent, content string) {
	ctx := context.Background()
	barrier, err := p.pool.Begin(ctx)
	check(t, err)
	defer barrier.Rollback(ctx)
	_, err = barrier.Exec(ctx, "LOCK TABLE outbox_activities IN SHARE MODE")
	check(t, err)
	body, err := json.Marshal(map[string]string{"content": content})
	check(t, err)
	req, err := http.NewRequest("POST", p.URL+"/api/v1/posts/"+parent+"/replies", strings.NewReader(string(body)))
	check(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	saved := make(chan error, 1)
	go func() {
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != 201 {
				err = fmt.Errorf("save reply: HTTP %d", resp.StatusCode)
			}
		}
		saved <- err
	}()
	eventually(t, "enqueue blocked by test barrier", func() bool {
		var waiting bool
		check(t, barrier.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
            WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database())
            AND relation='outbox_activities'::regclass AND mode='RowExclusiveLock' AND NOT granted)`).Scan(&waiting))
		return waiting
	})
	var committed bool
	check(t, barrier.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM replies WHERE post_id=$1 AND content=$2)", parent, content).Scan(&committed))
	if !committed {
		check(t, barrier.Rollback(ctx))
	}
	check(t, <-saved)
	p.stop()
}

type observation struct {
	Scenario   string `json:"scenario"`
	DowntimeUS int64  `json:"downtime_us"`
	RecoveryUS int64  `json:"recovery_us"`
	Copies     int    `json:"copies"`
}

func TestReplyRecovery(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires a local disposable TEST_DATABASE_URL with CREATEDB")
	}
	_, err := testdb.ParseLocalURL(raw)
	check(t, err)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, raw)
	check(t, err)
	t.Cleanup(admin.Close)
	a, b := peer{Name: "alpha.test", URL: localURL(t), manual: true}, peer{Name: "bravo.test", URL: localURL(t), manual: true}
	a.start(t, admin, b)
	b.start(t, admin, a)
	alice, bob := a.register(t, "alice"), b.register(t, "bobby")
	b.api(t, bob.Token, "/federation/follow", map[string]string{"handle": "alice@alpha.test"}, 200, nil)
	eventually(t, "signed follow", func() bool {
		var ok bool
		check(t, b.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM follows WHERE following_did=$1 AND status='accepted')", a.URL+"/ap/users/alice").Scan(&ok))
		return ok
	})

	// Keep each disposable pair below the real per-actor inbox rate limit.
	runs := 1
	if s := os.Getenv("PEER_TRIALS"); s != "" {
		runs, err = strconv.Atoi(s)
		check(t, err)
		if runs < 1 || runs > 4 {
			t.Fatal("PEER_TRIALS must be 1–4 per pair")
		}
	}
	for i := 0; i < runs; i++ {
		for _, scenario := range []string{"offline", "commit-crash", "drop-ack"} {
			text := fmt.Sprintf("%s trial %d", scenario, i)
			var post models.Post
			a.api(t, alice.Token, "/posts", url.Values{"content": {"Question " + text}, "visibility": {"public"}}, 201, &post)
			a.control(t, "drain")
			var remoteID string
			eventually(t, "original post", func() bool {
				return b.pool.QueryRow(ctx, "SELECT id FROM posts WHERE original_post_uri=$1", a.URL+"/posts/"+post.ID).Scan(&remoteID) == nil
			})
			visible := func() int {
				var replies []models.Reply
				a.api(t, alice.Token, "/posts/"+post.ID+"/replies", nil, 200, &replies)
				for _, r := range replies {
					if r.PostID != post.ID || r.Content != text || r.Username != "bobby" || !r.IsRemote {
						t.Fatal("unexpected reply on recovered thread")
					}
				}
				return len(replies)
			}
			mode := "offline"
			if scenario == "drop-ack" {
				mode = "drop-ack"
			}
			a.control(t, mode)
			down := time.Now()
			if scenario == "commit-crash" {
				b.crashAfterSave(t, bob.Token, remoteID, text)
				b.launch(t, a)
			} else {
				b.api(t, bob.Token, "/posts/"+remoteID+"/replies", map[string]string{"content": text}, 201, nil)
			}
			var local []models.Reply
			b.api(t, bob.Token, "/posts/"+remoteID+"/replies", nil, 200, &local)
			if len(local) != 1 || local[0].Content != text {
				t.Fatal("local reply was not durable")
			}
			b.control(t, "drain")
			observe := os.Getenv("PEER_OBSERVE") == "1"
			const filter = ` WHERE activity_type='Create' AND payload->'object'->>'content'=$1`
			if scenario != "commit-crash" || !observe {
				eventually(t, "failed attempt", func() bool {
					var n int
					check(t, b.pool.QueryRow(ctx, "SELECT count(*) FROM outbox_activities"+filter+" AND status='failed' AND next_retry_at IS NOT NULL", text).Scan(&n))
					return n >= 2
				})
			}
			before := visible()
			if (mode == "offline" && before != 0) || (mode == "drop-ack" && before != 1) {
				t.Fatalf("%s: %d visible before retry", scenario, before)
			}

			// Simulate backoff expiry without sleeping or changing production policy.
			_, err = b.pool.Exec(ctx, "UPDATE outbox_activities SET next_retry_at=now()"+filter+" AND status='failed' AND next_retry_at IS NOT NULL", text)
			check(t, err)
			a.control(t, "healthy")
			recovered := time.Now()
			b.control(t, "drain")
			copies := visible()
			elapsed := time.Since(recovered)
			var pending int
			check(t, b.pool.QueryRow(ctx, "SELECT count(*) FROM outbox_activities"+filter+" AND status<>'sent'", text).Scan(&pending))
			if pending != 0 {
				t.Fatalf("%s: %d undelivered rows after recovery", scenario, pending)
			}

			var sends, failures int
			check(t, b.pool.QueryRow(ctx, "SELECT count(*) FILTER (WHERE outcome='sent'),count(*) FILTER (WHERE outcome='unreachable') FROM delivery_samples").Scan(&sends, &failures))
			if sends == 0 || failures == 0 {
				t.Fatal("missing public delivery history")
			}
			t.Logf("monitor cumulative: %d sent, %d transport/server failures", sends, failures)
			obs, err := json.Marshal(observation{scenario, recovered.Sub(down).Microseconds(), elapsed.Microseconds(), copies})
			check(t, err)
			t.Logf("TRIAL %s", obs)
			if copies != 1 && !observe {
				t.Fatalf("%s: %d visible after recovery", scenario, copies)
			}
		}
	}
}

// The benchmark supplies a stub here so it can compile both versions with
// the same test transport and manual retry worker.
func startWebDelivery(ctx context.Context) { federation.StartPublicDelivery(ctx) }
