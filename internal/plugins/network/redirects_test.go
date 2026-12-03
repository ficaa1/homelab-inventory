package network

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

type redirectTestHost struct {
	client *http.Client
	dir    string
}

func (h redirectTestHost) HTTP() *http.Client { return h.client }
func (h redirectTestHost) CacheDir() string   { return h.dir }
func (h redirectTestHost) Logf(string, ...any) {
}
func (h redirectTestHost) Now() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) }

type fakeAdGuard struct {
	mu       sync.Mutex
	rewrites []adguardRewrite
	user     string
	pass     string
}

func (f *fakeAdGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if f.user != "" && (!ok || u != f.user || p != f.pass) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /control/status":
		json.NewEncoder(w).Encode(map[string]any{"version": "v0.107.60", "running": true})
	case "GET /control/rewrite/list":
		json.NewEncoder(w).Encode(f.rewrites)
	case "POST /control/rewrite/add":
		var rw adguardRewrite
		if err := json.NewDecoder(r.Body).Decode(&rw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.rewrites = append(f.rewrites, rw)
		w.WriteHeader(http.StatusOK)
	case "POST /control/rewrite/delete":
		var rw adguardRewrite
		if err := json.NewDecoder(r.Body).Decode(&rw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		next := make([]adguardRewrite, 0, len(f.rewrites))
		for _, cur := range f.rewrites {
			if cur.Domain == rw.Domain && cur.Answer == rw.Answer {
				continue
			}
			next = append(next, cur)
		}
		f.rewrites = next
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func TestRedirectValidationAndConfig(t *testing.T) {
	for _, bad := range []string{
		"RegionA",
		"=192.0.2.10",
		"RegionA=not-an-ip",
		"RegionA=192.0.2.10:relative/domains.map",
		"RegionA=192.0.2.10:/opt/../etc/passwd.map",
		"RegionA=192.0.2.10:/opt/vpn/domains.txt",
		"RegionA=192.0.2.10,Dup=192.0.2.10",
	} {
		if _, err := parseRedirectGateways(bad); err == nil {
			t.Errorf("expected gateway config %q to fail", bad)
		}
	}
	gws, err := parseRedirectGateways("RegionA=192.0.2.10:/opt/vpn/domains.map, RegionB=192.0.2.11")
	if err != nil || len(gws) != 2 || gws[0].IP != "192.0.2.10" || gws[0].MapFile != "/opt/vpn/domains.map" || gws[1].MapFile != "" {
		t.Fatalf("unexpected parsed gateways: %+v %v", gws, err)
	}

	for _, bad := range []string{"", "https://example.com", "example.com/path", "foo.*.com", "localhost", "-bad.com", "bad-.com", "a..b.com"} {
		if _, err := validateRedirectDomain(bad); err == nil {
			t.Errorf("expected domain %q to fail", bad)
		}
	}
	for in, want := range map[string]string{
		"Media.Example":   "media.example",
		"*.media.example": "*.media.example",
		" a-1.example.tv": "a-1.example.tv",
	} {
		got, err := validateRedirectDomain(in)
		if err != nil || got != want {
			t.Errorf("validateRedirectDomain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestRedirectsLifecycleAndSync(t *testing.T) {
	dir := t.TempDir()
	mapFile := filepath.Join(dir, "domains.map")
	if err := os.WriteFile(mapFile, []byte("# initial\nmedia.example 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ag := &fakeAdGuard{
		user: "admin",
		pass: "synthetic-secret",
		rewrites: []adguardRewrite{
			{Domain: "*.internal.example", Answer: "192.0.2.99"}, // unrelated rewrite; must never be touched
			{Domain: "media.example", Answer: "192.0.2.10"},
			{Domain: "*.media.example", Answer: "192.0.2.10"},
		},
	}
	srv := httptest.NewServer(ag)
	defer srv.Close()

	n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
	err := n.Configure(plugin.Config{
		"adguard_url":           srv.URL,
		"adguard_user":          "admin",
		"adguard_password":      "synthetic-secret",
		"vpn_redirect_gateways": "RegionA=192.0.2.10:" + mapFile,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Initial GET imports existing AdGuard rewrites and detects drift on *.media.example missing from domains.map.
	resp, err := n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	if err != nil || resp.Status != 200 {
		t.Fatalf("GET redirects: %d %v %s", resp.Status, err, resp.Body)
	}
	var initial redirectsAnswer
	if err := json.Unmarshal(resp.Body, &initial); err != nil {
		t.Fatal(err)
	}
	if !initial.Configured || initial.AdguardStatus != "ok" || len(initial.Redirects) != 2 || initial.DriftCount != 1 {
		t.Fatalf("unexpected initial state: %+v", initial)
	}

	// 2. Sync resolves drift and writes both domains to domains.map.
	resp, err = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
	if err != nil || resp.Status != 200 {
		t.Fatalf("POST sync: %d %v %s", resp.Status, err, resp.Body)
	}
	var synced redirectsAnswer
	json.Unmarshal(resp.Body, &synced)
	if synced.DriftCount != 0 || synced.ActiveCount != 2 {
		t.Fatalf("expected clean sync, got %+v", synced)
	}
	mapBytes, _ := os.ReadFile(mapFile)
	if !strings.Contains(string(mapBytes), "*.media.example 1;") || !strings.Contains(string(mapBytes), "media.example 1;") {
		t.Fatalf("unexpected domains.map after sync:\n%s", mapBytes)
	}

	// 3. Add a new site (multiple domains).
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "POST",
		Path:   "redirects",
		Body:   []byte(`{"domains":["news.example","*.news.example"],"gatewayIp":"192.0.2.10","group":"Group A"}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("POST redirects: %d %v %s", resp.Status, err, resp.Body)
	}
	var added redirectsAnswer
	json.Unmarshal(resp.Body, &added)
	if added.ActiveCount != 4 || added.DriftCount != 0 {
		t.Fatalf("expected 4 active redirects, got %+v", added)
	}

	// 4. Pause one domain: removed from AdGuard and domains.map, kept in list as paused.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"news.example","gatewayIp":"192.0.2.10","enabled":false}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("PUT pause: %d %v %s", resp.Status, err, resp.Body)
	}
	var paused redirectsAnswer
	json.Unmarshal(resp.Body, &paused)
	if paused.ActiveCount != 3 || paused.PausedCount != 1 || paused.DriftCount != 0 {
		t.Fatalf("expected 3 active, 1 paused, 0 drift; got %+v", paused)
	}
	mapBytes, _ = os.ReadFile(mapFile)
	if strings.Contains(string(mapBytes), "\nnews.example 1;") {
		t.Fatalf("paused domain remained in domains.map:\n%s", mapBytes)
	}

	// 4b. Edit domain, group, and move across gateways, plus reject duplicate rename.
	mapFile2 := filepath.Join(dir, "regionb-domains.map")
	if err := os.WriteFile(mapFile2, []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := n.Configure(plugin.Config{
		"adguard_url":           srv.URL,
		"adguard_user":          "admin",
		"adguard_password":      "synthetic-secret",
		"vpn_redirect_gateways": "RegionA=192.0.2.10:" + mapFile + ", RegionB=192.0.2.11:" + mapFile2,
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate rename collision returns 409.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"news.example","newDomain":"media.example","gatewayIp":"192.0.2.10"}`),
	})
	if err != nil || resp.Status != 409 {
		t.Fatalf("expected 409 on duplicate rename, got %d %v", resp.Status, err)
	}
	// Rename domain, change group, enable, and move to RegionB gateway.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"news.example","newDomain":"stream.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","group":"Group B","enabled":true}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("PUT edit/move: %d %v %s", resp.Status, err, resp.Body)
	}
	var edited redirectsAnswer
	json.Unmarshal(resp.Body, &edited)
	if edited.ActiveCount != 4 || edited.PausedCount != 0 || edited.DriftCount != 0 {
		t.Fatalf("expected 4 active, 0 paused, 0 drift after edit/move; got %+v", edited)
	}
	bMapBytes, _ := os.ReadFile(mapFile2)
	if !strings.Contains(string(bMapBytes), "stream.example 1;") {
		t.Fatalf("moved domain missing from target gateway domains.map:\n%s", bMapBytes)
	}

	// 5. Delete domain and verify unrelated AdGuard rewrite is untouched.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "DELETE",
		Path:   "redirects",
		Body:   []byte(`{"domain":"stream.example","gatewayIp":"192.0.2.11"}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("DELETE redirect: %d %v %s", resp.Status, err, resp.Body)
	}
	var afterDel redirectsAnswer
	json.Unmarshal(resp.Body, &afterDel)
	if len(afterDel.Redirects) != 3 || afterDel.PausedCount != 0 {
		t.Fatalf("expected 3 redirects after delete, got %+v", afterDel)
	}
	ag.mu.Lock()
	foundUnrelated := false
	for _, rw := range ag.rewrites {
		if rw.Domain == "*.internal.example" && rw.Answer == "192.0.2.99" {
			foundUnrelated = true
		}
	}
	ag.mu.Unlock()
	if !foundUnrelated {
		t.Fatal("unrelated AdGuard rewrite was modified or removed")
	}

	// 6. Test plugin Test() checks AdGuard and redacts secret.
	tr := n.Test(ctx)
	if !tr.OK || len(tr.Checks) == 0 || tr.Checks[0].Name != "AdGuard Home" {
		t.Fatalf("unexpected Test result: %+v", tr)
	}
	if strings.Contains(n.text("leaked synthetic-secret here"), "synthetic-secret") {
		t.Fatal("adguard_password was not redacted by n.text")
	}
}
