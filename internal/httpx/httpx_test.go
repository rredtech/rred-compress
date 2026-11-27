package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestEndpoints(t *testing.T) {
	m := NewMetrics()
	m.Processed("done", 900)
	m.Processed("skipped", 0)
	m.ObserveEncode(120 * time.Millisecond)
	m.SetQueue(7)
	m.RunFinished(time.Unix(1700000000, 0), nil)
	h := m.Handler()

	w := get(t, h, "/healthz")
	var body map[string]any
	json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != 200 || body["ok"] != true || body["queue"] != 7.0 || body["last_run"] != 1700000000.0 {
		t.Fatalf("healthz %d %v", w.Code, body)
	}

	text := get(t, h, "/metrics").Body.String()
	for _, want := range []string{
		`rred_compress_processed_total{status="done"} 1`,
		`rred_compress_processed_total{status="failed"} 0`,
		"rred_compress_bytes_saved_total 900",
		"rred_compress_queue_depth 7",
		`rred_compress_encode_seconds_bucket{le="0.1"} 0`,
		`rred_compress_encode_seconds_bucket{le="0.15"} 1`,
		`rred_compress_encode_seconds_bucket{le="+Inf"} 1`,
		"rred_compress_encode_seconds_count 1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics missing %q", want)
		}
	}

	m.RunFinished(time.Now(), errors.New("disk full"))
	if w := get(t, h, "/healthz"); w.Code != 503 || !strings.Contains(w.Body.String(), "disk full") {
		t.Fatalf("unhealthy: %d %s", w.Code, w.Body)
	}
}
