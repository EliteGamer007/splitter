// Package monitor streams aggregate public delivery telemetry inside the API process.
package monitor

import (
	"context"
	_ "embed"
	"encoding/json"
	"net"
	"sync"

	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"splitter/internal/db"
)

//go:embed snapshot.sql
var query string

// The sender never waits for a database read or for a slow client.
var signals struct {
	sync.Mutex
	revision uint64
	wake     chan struct{}
}

func Changed() {
	signals.Lock()
	defer signals.Unlock()
	signals.revision++
	if signals.wake != nil {
		close(signals.wake)
		signals.wake = nil
	}
}

func subscribe() (uint64, <-chan struct{}) {
	signals.Lock()
	defer signals.Unlock()
	if signals.wake == nil {
		signals.wake = make(chan struct{})
	}
	return signals.revision, signals.wake
}

type Worker struct {
	UnimplementedMonitorServer
	limit      int
	mu         sync.Mutex
	cached     *Snapshot
	version    uint64
	readAt     time.Time
	nextChange time.Time
}

func (w *Worker) snapshot(ctx context.Context, version uint64) (*Snapshot, time.Duration, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A quiet stream refreshes only to age out stale data. After an idle period
	// the first change is immediate. Subsequent changes coalesce for one second.
	if w.cached != nil {
		if version < w.version {
			return w.cached, time.Second, nil
		}
		if version == w.version && time.Since(w.readAt) < 45*time.Second {
			return w.cached, time.Until(w.readAt.Add(45 * time.Second)), nil
		}
		if wait := time.Until(w.nextChange); wait > 0 {
			return w.cached, wait, nil
		}
		if version != w.version {
			w.nextChange = time.Now().Add(time.Second)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var raw []byte

	if err := db.GetDB().QueryRow(ctx, query, w.limit).Scan(&raw); err != nil {
		return nil, 0, err
	}
	s := new(Snapshot)
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, 0, err
	}
	w.cached, w.version, w.readAt = s, version, time.Now()
	return s, 45 * time.Second, nil
}

func (w *Worker) Watch(_ *Subscription, stream grpc.ServerStreamingServer[Snapshot]) error {

	var previous *Snapshot
	for {
		version, wake := subscribe()
		s, wait, err := w.snapshot(stream.Context(), version)
		if err != nil {
			return status.Error(codes.Unavailable, "delivery statistics unavailable")
		}
		if previous != s {
			if err := stream.Send(s); err != nil {
				return err
			}
			previous = s
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-wake:
		case <-time.After(wait):
		}
	}
}

// Open creates a private in-memory transport. There is no TCP port or external RPC.
func Open(limit int) (MonitorClient, func(), error) {
	if limit <= 0 {
		limit = 6
	}
	l := bufconn.Listen(64 << 10)
	s := grpc.NewServer()
	RegisterMonitorServer(s, &Worker{limit: limit})
	go s.Serve(l)
	conn, err := grpc.NewClient("passthrough:///delivery", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }))
	if err != nil {
		s.Stop()
		l.Close()
		return nil, nil, err
	}
	return NewMonitorClient(conn), func() { conn.Close(); s.Stop(); l.Close() }, nil
}
