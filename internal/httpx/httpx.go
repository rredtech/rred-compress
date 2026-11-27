// Package httpx serves /healthz and Prometheus /metrics from in-process counters.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

var statuses = []string{"done", "skipped", "gone", "failed"}

// Buckets cover a fast WebP thumbnail up to a slow AVIF encode of a huge PNG.
var buckets = []float64{0.025, 0.05, 0.1, 0.15, 0.25, 0.5, 1, 2.5, 5, 10}

type Metrics struct {
	mu         sync.Mutex
	processed  map[string]int64
	bytesSaved int64
	queue      int64
	lastRun    int64
	lastErr    error
	histCounts []int64
	histSum    float64
	histN      int64
}

func NewMetrics() *Metrics {
	return &Metrics{processed: map[string]int64{}, histCounts: make([]int64, len(buckets))}
}

func (m *Metrics) Processed(status string, saved int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.processed[status]++
	m.bytesSaved += saved
}

func (m *Metrics) ObserveEncode(d time.Duration) {
	s := d.Seconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, b := range buckets {
		if s <= b {
			m.histCounts[i]++
		}
	}
	m.histSum += s
	m.histN++
}

func (m *Metrics) SetQueue(n int) {
	m.mu.Lock()
	m.queue = int64(n)
	m.mu.Unlock()
}

func (m *Metrics) RunFinished(at time.Time, err error) {
	m.mu.Lock()
	m.lastRun, m.lastErr = at.Unix(), err
	m.mu.Unlock()
}

func (m *Metrics) healthz(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	body := map[string]any{"ok": m.lastErr == nil, "queue": m.queue, "last_run": m.lastRun}
	if m.lastErr != nil {
		body["error"] = m.lastErr.Error()
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if body["ok"] == false {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(body)
}

func (m *Metrics) metrics(w http.ResponseWriter, _ *http.Request) {
	var b strings.Builder
	m.mu.Lock()
	b.WriteString("# HELP rred_compress_processed_total Images processed, by outcome.\n")
	b.WriteString("# TYPE rred_compress_processed_total counter\n")
	for _, s := range statuses {
		fmt.Fprintf(&b, "rred_compress_processed_total{status=%q} %d\n", s, m.processed[s])
	}
	b.WriteString("# HELP rred_compress_bytes_saved_total Bytes removed from the media cache.\n")
	b.WriteString("# TYPE rred_compress_bytes_saved_total counter\n")
	fmt.Fprintf(&b, "rred_compress_bytes_saved_total %d\n", m.bytesSaved)
	b.WriteString("# HELP rred_compress_queue_depth Images waiting to be processed.\n")
	b.WriteString("# TYPE rred_compress_queue_depth gauge\n")
	fmt.Fprintf(&b, "rred_compress_queue_depth %d\n", m.queue)
	b.WriteString("# HELP rred_compress_encode_seconds Time to load, resize and encode one image.\n")
	b.WriteString("# TYPE rred_compress_encode_seconds histogram\n")
	for i, le := range buckets {
		fmt.Fprintf(&b, "rred_compress_encode_seconds_bucket{le=\"%g\"} %d\n", le, m.histCounts[i])
	}
	fmt.Fprintf(&b, "rred_compress_encode_seconds_bucket{le=\"+Inf\"} %d\n", m.histN)
	fmt.Fprintf(&b, "rred_compress_encode_seconds_sum %g\n", m.histSum)
	fmt.Fprintf(&b, "rred_compress_encode_seconds_count %d\n", m.histN)
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.Write([]byte(b.String()))
}

func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", m.healthz)
	mux.HandleFunc("GET /metrics", m.metrics)
	return mux
}

// Serve listens on addr until ctx ends. Listen errors are returned before serving starts.
func Serve(ctx context.Context, addr string, m *Metrics) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: m.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("http server stopped", "err", err)
		}
	}()
	return nil
}
