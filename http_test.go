package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestSlowDownload: an answer that keeps arriving slowly is read to the end even when it
// takes longer than the limits for silence; a pause longer than webIdle ends it, and so
// does a server that does not start to answer within webTimeout.
func TestSlowDownload(t *testing.T) {
	defer func(a, b time.Duration) { webTimeout, webIdle = a, b }(webTimeout, webIdle)
	webTimeout, webIdle = 300*time.Millisecond, 300*time.Millisecond
	pause := make(chan time.Duration, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/late" {
			time.Sleep(time.Second)
		}
		for i := 0; i < 40; i++ { // 40 x 20 ms = 800 ms, more than both limits
			w.Write([]byte("<nzb>"))
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		select {
		case d := <-pause:
			time.Sleep(d)
		default:
		}
		w.Write([]byte("</end>"))
	}))
	defer srv.Close()

	t0 := time.Now()
	body, err := loadURL(srv.URL + "/steady")
	if err != nil {
		t.Fatalf("steady answer: %v", err)
	}
	if !strings.HasSuffix(body, "</end>") || len(body) != 40*5+6 {
		t.Fatalf("steady answer incomplete: %d bytes", len(body))
	}
	if d := time.Since(t0); d < 700*time.Millisecond {
		t.Fatalf("steady answer took only %v, the test proves nothing", d)
	}

	pause <- 2 * time.Second
	t0 = time.Now()
	if _, err := loadURL(srv.URL + "/pause"); err == nil || !strings.Contains(err.Error(), "no data for") {
		t.Fatalf("pause: want 'no data for', got %v", err)
	}
	if d := time.Since(t0); d > 1800*time.Millisecond {
		t.Fatalf("pause noticed only after %v", d)
	}

	if _, err := loadURL(srv.URL + "/late"); err == nil || !strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("late: want 'no answer within', got %v", err)
	}
}
