package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"splitter/internal/monitor"
)

// DeliveryStream shares one worker and connection until the last viewer leaves.
func (h *AdminHandler) DeliveryStream(limit int) echo.HandlerFunc {
	var mu sync.Mutex
	var client monitor.MonitorClient
	var closeWorker func()
	viewers := 0
	return func(c echo.Context) error {
		if err := h.requireModOrAdmin(c); err != nil {
			return err
		}
		mu.Lock()
		if viewers >= 8 {
			mu.Unlock()
			return echo.NewHTTPError(429)
		}
		if viewers == 0 {
			var err error
			client, closeWorker, err = monitor.Open(limit)
			if err != nil {
				mu.Unlock()
				return echo.NewHTTPError(503)
			}
		}
		viewers++
		rpc := client
		mu.Unlock()
		defer func() {
			mu.Lock()
			defer mu.Unlock()
			viewers--
			if viewers == 0 {
				closeWorker()
			}
		}()
		ctx, cancel := context.WithTimeout(c.Request().Context(), 3*time.Minute)
		defer cancel()
		stream, err := rpc.Watch(ctx, &monitor.Subscription{})
		if err != nil {
			return echo.NewHTTPError(503)
		}
		r := c.Response()
		r.Header().Set("Content-Type", "text/event-stream")
		r.Header().Set("Cache-Control", "no-store, no-transform")
		r.Header().Set("X-Accel-Buffering", "no")
		controller := http.NewResponseController(r.Writer)
		defer controller.SetWriteDeadline(time.Time{})
		for {
			s, err := stream.Recv()
			if err != nil {
				if !r.Committed {
					return echo.NewHTTPError(503, "Monitoring unavailable")
				}
				return nil
			}
			b, err := json.Marshal(s)
			if err != nil {
				return err
			}
			controller.SetWriteDeadline(time.Now().Add(75 * time.Second))
			if _, err = fmt.Fprintf(r, "data: %s\n\n", b); err != nil {
				return nil
			}
			if err = controller.Flush(); err != nil {
				return nil
			}
		}
	}
}
