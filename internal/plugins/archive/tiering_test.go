package archive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

func TestTieringRelay(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "GET" {
			var in map[string]any
			if json.NewDecoder(r.Body).Decode(&in) != nil || in["requestedBy"] != "Owner" {
				t.Error("wrong actor")
			}
		}
		if r.URL.Path == "/tiering/move" {
			w.WriteHeader(409)
		}
		w.Write([]byte(`{"error":"Busy"}`))
	}))
	defer server.Close()
	p := New(host{server.Client()}).(*Integration)
	if err := p.Configure(plugin.Config{"policy_url": server.URL}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "tiering", "", 200},
		{"POST", "tiering/run", "{}", 200},
		{"POST", "tiering/stop", "{}", 200},
		{"POST", "tiering/dismiss", "{}", 200},
		{"POST", "tiering/move", `{"kind":"radarr","id":9}`, 409},
		{"POST", "tiering/keep", `{"kind":"sonarr","id":9,"keep":false}`, 200},
		{"PUT", "tiering/settings", `{"enabled":false,"startBelowGB":100,"stopAtGB":200,"idleDays":12,"unplayedDays":30,"start":"23:30","end":"04:00"}`, 200},
		{"POST", "tiering/keep", `{"kind":"sonarr","id":1}`, 400},
		{"POST", "tiering/move", `{"kind":"sonarr","id":1,"keep":false}`, 400},
		{"POST", "tiering/move", `{"kind":"sonarr","id":1,"id":2}`, 400},
		{"POST", "tiering/move", `{"kind":"radarr","id":1,"requestedBy":"forged"}`, 400},
		{"POST", "tiering/run", `{"requestedBy":""}`, 400},
		{"POST", "tiering/stop", "null", 400},
		{"PUT", "tiering/settings", `{"enabled":true}`, 400},
	} {
		before := calls
		res, err := p.API(context.Background(), plugin.APIRequest{Method: tc.method, Path: tc.path, Body: []byte(tc.body), Actor: "Owner"})
		if err != nil || res.Status != tc.status || calls-before != map[bool]int{true: 0, false: 1}[tc.status == 400] || p.APITimeout(tc.method, tc.path) != 25*time.Second {
			t.Errorf("%s status=%d err=%v calls=%d", tc.path, res.Status, err, calls-before)
		}
	}
}

func TestTieringAlerts(t *testing.T) {
	for _, tc := range []struct {
		code         int
		body         string
		warn, failed bool
	}{
		{404, "404 page not found", false, false},
		{200, `{"configured":false}`, false, false},
		{200, `{"configured":true,"job":{"phase":"moving"}}`, false, false},
		{200, `{"configured":true,"job":{"kind":"sonarr","id":7,"title":"Show","phase":"halted"},"run":null}`, true, false},
		{200, `{"configured":true,"job":{"kind":"sonarr","id":7,"title":"Show","phase":"halted"},"candidates":[],"settings":{"enabled":false}}`, true, false},
		{200, `{"configured":true}`, false, false},
		{500, `{}`, false, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/tiering" || r.URL.RawQuery != "summary=1" {
				t.Error("unexpected alert route")
			}
			w.WriteHeader(tc.code)
			w.Write([]byte(tc.body))
		}))
		p := New(host{server.Client()}).(*Integration)
		if err := p.Configure(plugin.Config{"policy_url": server.URL}); err != nil {
			t.Fatal(err)
		}
		a, err := p.Alerts(context.Background())
		server.Close()
		if (err != nil) != tc.failed || (len(a) > 0) != tc.warn || tc.warn && (len(a) != 1 || a[0].Subject != "sonarr:7" || a[0].Severity != "warning" || a[0].Summary != "Auto-move stopped for Show") {
			t.Errorf("alerts %+v err=%v", a, err)
		}
	}
}
