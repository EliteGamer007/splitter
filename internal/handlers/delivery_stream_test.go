package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"github.com/labstack/echo/v4"
	"net/http"
	"net/http/httptest"
	"splitter/internal/monitor"
	"strings"
	"testing"
	"time"
)

func TestDeliveryStream(t *testing.T) {
	p := inboxTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	exec := func(q string) {
		t.Helper()
		if _, err := p.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO outbox_activities(activity_type,payload,target_inbox,status,next_retry_at,source_post_id)
 VALUES('Create','{}','https://peer.invalid/privatepath','pending',now(),gen_random_uuid()),
 ('Create','{}','https://legacy.invalid/privatepath','pending',now(),NULL)`)
	e := echo.New()
	handle := (&AdminHandler{}).DeliveryStream(6)
	e.GET("/", func(c echo.Context) error { c.Set("role", "moderator"); return handle(c) })
	e.GET("/denied", handle)
	srv := httptest.NewServer(e)
	defer srv.Close()
	denied, err := http.Get(srv.URL + "/denied")
	if err != nil {
		t.Fatal(err)
	}
	denied.Body.Close()
	if denied.StatusCode != 403 {
		t.Fatal(denied.StatusCode)
	}
	open := func() *http.Response {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 {
			res.Body.Close()
			t.Fatal(res.Status)
		}
		return res
	}
	read := func(r *bufio.Reader) *monitor.Snapshot {
		t.Helper()
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "privatepath") || strings.Contains(line, "legacy.invalid") {
			t.Fatal("private details in stream")
		}
		r.ReadString('\n')
		s := new(monitor.Snapshot)
		if err = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), s); err != nil {
			t.Fatal(err)
		}
		t.Logf("frame %d bytes", len(line)+1)
		return s
	}
	start := time.Now()
	res := open()
	defer res.Body.Close()
	r := bufio.NewReader(res.Body)
	s := read(r)
	t.Log("first snapshot", time.Since(start))
	if s.Backlog != 1 || len(s.Hours) != 24 || len(s.Peers) != 0 {
		t.Fatal(s)
	}
	exec(`UPDATE outbox_activities SET status='failed',retry_count=1,last_error='inbox HTTP 503',last_attempt_at=now();
 UPDATE outbox_activities SET status='failed',retry_count=6,last_error='attempts exhausted: inbox HTTP 503',last_attempt_at=now(),next_retry_at=NULL;`)
	start = time.Now()
	for i := 0; i < 1000; i++ {
		monitor.Changed()
	}
	s = read(r)
	t.Log("burst to browser", time.Since(start))
	if s.Exhausted != 1 || s.Backlog != 0 || len(s.Peers) != 1 || s.Peers[0].State != "Possible outage" {
		t.Fatal(s)
	}
	exec(`UPDATE outbox_activities SET status='sent',last_attempt_at=now()-interval '50 milliseconds',last_error=NULL WHERE source_post_id IS NOT NULL`)
	monitor.Changed()
	s = read(r)
	if s.SentMinute != 1 || s.LatencyMs < 49 || s.Incidents[0].Kind != "Recovered" {
		t.Fatal(s)
	}
	res.Body.Close()
	exec(`UPDATE delivery_samples SET observed_at=observed_at-interval '16 minutes'`)
	monitor.Changed()
	time.Sleep(1100 * time.Millisecond)
	res2 := open()
	defer res2.Body.Close()
	s = read(bufio.NewReader(res2.Body))
	if s.Delivered != 1 || s.SentMinute != 0 || s.Peers[0].State != "Stale" {
		t.Fatal(s)
	}
}

func TestDeliveryBudget(t *testing.T) {
	p := inboxTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := p.Exec(ctx, `INSERT INTO delivery_samples(slot,observed_at,host,outcome,duration_ms)
 SELECT i,now() - i*interval '10 seconds','peer'||(i%20)||'.invalid',
 CASE WHEN i%7=0 THEN 'unreachable' ELSE 'sent' END,50 FROM generate_series(0,8191) i`)
	if err != nil {
		t.Fatal(err)
	}
	before := p.Stat().AcquireCount()
	for i := 0; i < 1000; i++ {
		monitor.Changed()
	}
	if p.Stat().AcquireCount() != before {
		t.Fatal("idle query")
	}
	client, stop, err := monitor.Open(6)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	start := time.Now()
	var streams []interface {
		Recv() (*monitor.Snapshot, error)
	}
	for i := 0; i < 8; i++ {
		stream, err := client.Watch(ctx, &monitor.Subscription{})
		if err != nil {
			t.Fatal(err)
		}
		streams = append(streams, stream)
	}
	for _, stream := range streams {
		s, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if !s.Limited || len(s.Peers) != 16 {
			t.Fatal("missing samples")
		}
	}
	t.Logf("8192 samples, 8 subscribers, first frames %v, reads %d", time.Since(start), p.Stat().AcquireCount()-before)
	if p.Stat().AcquireCount() != before+1 {
		t.Fatal("duplicate reads")
	}
	start = time.Now()
	monitor.Changed()
	for _, stream := range streams {
		if _, err = stream.Recv(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("all viewers updated %v", time.Since(start))
	if p.Stat().AcquireCount() != before+2 {
		t.Fatal("duplicate reads on update")
	}
	time.Sleep(1100 * time.Millisecond)
	if p.Stat().AcquireCount() != before+2 {
		t.Fatal("unnecessary quiet reads")
	}
}
