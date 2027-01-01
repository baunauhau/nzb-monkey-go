package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// fakeSabQueue answers the queue state and records the commands.
func fakeSabQueue(t *testing.T, queue, command string) (calls func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("mode") == "queue" {
			fmt.Fprint(w, queue)
			return
		}
		mu.Lock()
		got = append(got, q.Get("mode")+q.Get("name")+q.Get("value"))
		mu.Unlock()
		fmt.Fprint(w, command)
	}))
	t.Cleanup(srv.Close)
	sabnzbdTestConf(t, srv)
	targets, pause, settle := conf.General.Targets, conf.Sabnzbd.PauseForSearch, sabPauseSettle
	t.Cleanup(func() {
		conf.General.Targets, conf.Sabnzbd.PauseForSearch, sabPauseSettle = targets, pause, settle
		sabResume = nil
	})
	conf.General.Targets, conf.Sabnzbd.PauseForSearch, sabPauseSettle = []string{"SABNZBD"}, true, 0
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(got) }
}

func TestPauseSabnzbd(t *testing.T) {
	const ok = `{"status":true}`
	both := []string{"configset_pause30", "resume"}
	for _, c := range []struct {
		name, queue, command string
		set                  func()
		want                 []string
	}{
		{"downloading", `{"queue":{"paused":false,"status":"Downloading"}}`, ok, nil, both},
		{"idle", `{"queue":{"paused":false,"status":"Idle"}}`, ok, nil, nil},
		{"paused by the user", `{"queue":{"paused":true,"status":"Paused"}}`, ok, nil, nil},
		{"NZB key only", `{"status":false,"error":"API Key Incorrect"}`, `{"status":false,"error":"API Key Incorrect"}`, nil, nil},
		{"switched off", `{"queue":{"status":"Downloading"}}`, ok, func() { conf.Sabnzbd.PauseForSearch = false }, nil},
		{"not a target", `{"queue":{"status":"Downloading"}}`, ok, func() { conf.General.Targets = []string{"EXECUTE"} }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := fakeSabQueue(t, c.queue, c.command)
			if c.set != nil {
				c.set()
			}
			pauseSabnzbd()
			resumeSabnzbd()
			resumeSabnzbd() // once only
			if got := calls(); !slices.Equal(got, c.want) {
				t.Errorf("calls %v, want %v", got, c.want)
			}
		})
	}
}
