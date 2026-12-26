package health

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReporter(t *testing.T) {
	hits := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { hits <- r.URL.String() }))
	defer srv.Close()
	r := newReporter(srv.URL+"/push/t?status=up", srv.URL+"/push/t?status=down", slog.New(slog.DiscardHandler), time.Hour, 0)

	expect := func(want string) {
		t.Helper()
		select {
		case got := <-hits:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no request, want %s", want)
		}
	}
	r.Report(true)
	expect("/push/t?status=up")
	r.Report(true) // within the minimum interval
	r.Report(false)
	expect("/push/t?status=down")
	r.Report(true) // a change is never held back
	r.Close()
	expect("/push/t?status=up")
	if len(hits) != 0 {
		t.Errorf("unexpected extra request %s", <-hits)
	}
}

func TestReporterRetriesAndHidesURL(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	r := newReporter(srv.URL+"/secret-token", "", log, 0, 0)
	r.Report(true)
	r.Close()
	if n.Load() != attempts {
		t.Errorf("got %d attempts, want %d", n.Load(), attempts)
	}
	srv.Close()
	r = newReporter(srv.URL+"/secret-token", "", log, 0, 0)
	r.Report(true)
	r.Close()
	if out := buf.String(); strings.Count(out, "health report failed") != 2 || strings.Contains(out, "secret-token") {
		t.Errorf("unexpected log: %s", out)
	}
}

func TestReporterWithoutDownURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) }))
	defer srv.Close()
	r := newReporter(srv.URL, "", slog.New(slog.DiscardHandler), 0, 0)
	r.Report(false)
	r.Close()
}
