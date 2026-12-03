package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	mu              sync.Mutex
	rewrites        []adguardRewrite
	globalEnabled   *bool
	user            string
	pass            string
	failAddDomain   string
	addCallSequence []string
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
	case "GET /control/rewrite/settings":
		if f.globalEnabled == nil {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]bool{"enabled": *f.globalEnabled})
	case "GET /control/rewrite/list":
		json.NewEncoder(w).Encode(f.rewrites)
	case "POST /control/rewrite/add":
		var rw adguardRewrite
		if err := json.NewDecoder(r.Body).Decode(&rw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.addCallSequence = append(f.addCallSequence, "add:"+rw.Domain+"->"+rw.Answer)
		if f.failAddDomain != "" && rw.Domain == f.failAddDomain {
			http.Error(w, "injected failure", http.StatusInternalServerError)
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
		f.addCallSequence = append(f.addCallSequence, "del:"+rw.Domain+"->"+rw.Answer)
		next := make([]adguardRewrite, 0, len(f.rewrites))
		for _, cur := range f.rewrites {
			if cur.Domain == rw.Domain && cur.Answer == rw.Answer && cur.isEnabled() == rw.isEnabled() {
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

func writeAppliedReceipt(t *testing.T, mapFile string) {
	t.Helper()
	b, err := os.ReadFile(mapFile)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	receipt := filepath.Join(filepath.Dir(mapFile), appliedFileBaseName)
	if err := os.WriteFile(receipt, []byte(hex.EncodeToString(sum[:])+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRedirectValidationAndConfig(t *testing.T) {
	for _, bad := range []string{
		"RegionA",
		"=192.0.2.10",
		"RegionA=not-an-ip",
		"RegionA=192.0.2.10:relative/domains.map",
		"RegionA=192.0.2.10:/opt/../etc/domains.map",
		"RegionA=192.0.2.10:/opt/vpn/other.conf",
		"RegionA=192.0.2.10:/domains.map",
		"RegionA=192.0.2.10,Dup=192.0.2.10",
		"RegionA=192.0.2.10:/opt/vpn/domains.map,RegionB=192.0.2.11:/opt/vpn/domains.map",
	} {
		if _, err := parseRedirectGateways(bad); err == nil {
			t.Errorf("expected gateway config %q to fail", bad)
		}
	}
	gws, err := parseRedirectGateways("RegionA=192.0.2.10:/opt/vpn-a/domains.map, RegionB=192.0.2.11")
	if err != nil || len(gws) != 2 || gws[0].IP != "192.0.2.10" || gws[0].MapFile != "/opt/vpn-a/domains.map" || gws[1].MapFile != "" {
		t.Fatalf("unexpected parsed gateways: %+v %v", gws, err)
	}

	for _, bad := range []string{"", "https://example.com", "example.com/path", "foo.*.com", "localhost", "-bad.com", "bad-.com", "a..b.com", ".example.com"} {
		if _, err := validateRedirectDomain(bad); err == nil {
			t.Errorf("expected domain %q to fail", bad)
		}
	}
	for in, want := range map[string]string{
		"Media.Example":    "media.example",
		"*.media.example":  "*.media.example",
		" a-1.sub.example": "a-1.sub.example",
	} {
		got, err := validateRedirectDomain(in)
		if err != nil || got != want {
			t.Errorf("validateRedirectDomain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestMapParserAndSymlinkSafety(t *testing.T) {
	base := t.TempDir()
	// Real directory with valid inline comment map.
	dirA := filepath.Join(base, "gw-a")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	mapA := filepath.Join(dirA, "domains.map")
	if err := os.WriteFile(mapA, []byte("# header\nmedia.example 1; # inline comment\n*.media.example 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := readMapDomains(mapA)
	if err != nil || !res.domains["media.example"] || !res.domains["*.media.example"] || res.applied {
		t.Fatalf("unexpected map parse result: %+v %v", res, err)
	}
	writeAppliedReceipt(t, mapA)
	res, err = readMapDomains(mapA)
	if err != nil || !res.applied {
		t.Fatalf("expected applied=true with matching receipt, got %+v %v", res, err)
	}

	// Reject leading-dot .example.com syntax rather than silently misreading.
	if err := os.WriteFile(mapA, []byte(".media.example 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readMapDomains(mapA); err == nil {
		t.Fatal("expected leading-dot nginx map entry to be rejected")
	}

	// Reject symlinked target file and symlinked parent directory.
	linkDir := filepath.Join(base, "link-gw")
	if err := os.Symlink(dirA, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := writeMapDomains(filepath.Join(linkDir, "domains.map"), []string{"media.example"}); err == nil {
		t.Fatal("expected write through symlinked parent directory to be rejected")
	}
	symTargetDir := filepath.Join(base, "gw-sym")
	if err := os.MkdirAll(symTargetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mapA, filepath.Join(symTargetDir, "domains.map")); err != nil {
		t.Fatal(err)
	}
	if err := writeMapDomains(filepath.Join(symTargetDir, "domains.map"), []string{"media.example"}); err == nil {
		t.Fatal("expected write over symlinked domains.map to be rejected")
	}
}

func TestRedirectsLifecycleAndSync(t *testing.T) {
	dir := t.TempDir()
	gwADir := filepath.Join(dir, "gw-a")
	gwBDir := filepath.Join(dir, "gw-b")
	if err := os.MkdirAll(gwADir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gwBDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mapFile := filepath.Join(gwADir, "domains.map")
	mapFile2 := filepath.Join(gwBDir, "domains.map")
	if err := os.WriteFile(mapFile, []byte("# initial\nmedia.example 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapFile2, []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dis := false
	ag := &fakeAdGuard{
		user: "admin",
		pass: "synthetic-secret",
		rewrites: []adguardRewrite{
			{Domain: "*.internal.example", Answer: "192.0.2.99"}, // unrelated rewrite; must never be touched
			{Domain: "media.example", Answer: "192.0.2.10"},
			{Domain: "*.media.example", Answer: "192.0.2.10"},
			{Domain: "bad;injection.example", Answer: "192.0.2.10"}, // invalid upstream hostname must be skipped
			{Domain: "disabled.example", Answer: "192.0.2.10", Enabled: &dis},
		},
	}
	srv := httptest.NewServer(ag)
	defer srv.Close()

	n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
	err := n.Configure(plugin.Config{
		"adguard_url":           srv.URL,
		"adguard_user":          "admin",
		"adguard_password":      "synthetic-secret",
		"vpn_redirect_gateways": "RegionA=192.0.2.10:" + mapFile + ", RegionB=192.0.2.11:" + mapFile2,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Initial GET imports valid AdGuard rewrites (including disabled as paused), skips invalid hostname with diagnostic, detects drift on *.media.example.
	resp, err := n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	if err != nil || resp.Status != 200 {
		t.Fatalf("GET redirects: %d %v %s", resp.Status, err, resp.Body)
	}
	var initial redirectsAnswer
	if err := json.Unmarshal(resp.Body, &initial); err != nil {
		t.Fatal(err)
	}
	if !initial.Configured || initial.AdguardStatus != "ok" || len(initial.Redirects) != 3 || initial.DriftCount != 1 || initial.PausedCount != 1 {
		t.Fatalf("unexpected initial state: %+v", initial)
	}
	if len(initial.Diagnostics) == 0 {
		t.Fatalf("expected diagnostic for skipped invalid upstream hostname")
	}

	// 2. Sync writes domains.map (excluding invalid and disabled domains) and reports pending until applied receipt matches.
	resp, err = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
	if err != nil || resp.Status != 200 {
		t.Fatalf("POST sync: %d %v %s", resp.Status, err, resp.Body)
	}
	var synced redirectsAnswer
	json.Unmarshal(resp.Body, &synced)
	if synced.DriftCount != 0 || synced.ActiveCount != 2 || synced.Gateways[0].MapStatus != "pending" {
		t.Fatalf("expected clean sync with pending reload status, got %+v", synced)
	}
	writeAppliedReceipt(t, mapFile)
	resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	json.Unmarshal(resp.Body, &synced)
	if synced.Gateways[0].MapStatus != "synced" {
		t.Fatalf("expected synced after applied receipt, got %s", synced.Gateways[0].MapStatus)
	}
	mapBytes, _ := os.ReadFile(mapFile)
	if strings.Contains(string(mapBytes), "bad;injection") || !strings.Contains(string(mapBytes), "*.media.example 1;") {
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

	// 4. Pause one domain and verify paused-still-in-map drift is counted ONCE (not double-counted).
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"news.example","gatewayIp":"192.0.2.10","enabled":false}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("PUT pause: %d %v %s", resp.Status, err, resp.Body)
	}
	// Inject news.example back into domains.map to verify single drift count.
	curMap, _ := os.ReadFile(mapFile)
	os.WriteFile(mapFile, append(curMap, []byte("news.example 1;\n")...), 0o644)
	resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	var drifted redirectsAnswer
	json.Unmarshal(resp.Body, &drifted)
	if drifted.DriftCount != 1 {
		t.Fatalf("paused domain in map should count as 1 drift, got %d", drifted.DriftCount)
	}

	// 5. Add-before-delete on rename: injected add failure must NOT delete old AdGuard entry.
	ag.mu.Lock()
	ag.failAddDomain = "broken.example"
	ag.addCallSequence = nil
	ag.mu.Unlock()
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"media.example","newDomain":"broken.example","gatewayIp":"192.0.2.10","enabled":true}`),
	})
	if err != nil || resp.Status != 502 {
		t.Fatalf("expected 502 on injected add failure, got %d %v", resp.Status, err)
	}
	ag.mu.Lock()
	for _, call := range ag.addCallSequence {
		if strings.HasPrefix(call, "del:media.example") {
			t.Fatalf("old rewrite was deleted before replacement succeeded: %v", ag.addCallSequence)
		}
	}
	ag.failAddDomain = ""
	ag.addCallSequence = nil
	ag.mu.Unlock()

	// 6. Conflicting target detection: adding a domain with an unrelated AdGuard rewrite fails with 409.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "POST",
		Path:   "redirects",
		Body:   []byte(`{"domains":["*.internal.example"],"gatewayIp":"192.0.2.10"}`),
	})
	if err != nil || resp.Status != 409 {
		t.Fatalf("expected 409 on conflicting AdGuard rewrite, got %d %v", resp.Status, err)
	}

	// 7. Successful rename + cross-gateway move orders add before delete and updates both maps.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"news.example","newDomain":"stream.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","group":"Group B","enabled":true}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("PUT edit/move: %d %v %s", resp.Status, err, resp.Body)
	}
	bMapBytes, _ := os.ReadFile(mapFile2)
	if !strings.Contains(string(bMapBytes), "stream.example 1;") {
		t.Fatalf("moved domain missing from target gateway domains.map:\n%s", bMapBytes)
	}

	// 8. Delete moved domain and verify unrelated AdGuard rewrite is untouched.
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "DELETE",
		Path:   "redirects",
		Body:   []byte(`{"domain":"stream.example","gatewayIp":"192.0.2.11"}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("DELETE redirect: %d %v %s", resp.Status, err, resp.Body)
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

	// 9. Global AdGuard rewrite disabled flag surfaces diagnostic.
	off := false
	ag.mu.Lock()
	ag.globalEnabled = &off
	ag.mu.Unlock()
	resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	var globOff redirectsAnswer
	json.Unmarshal(resp.Body, &globOff)
	if !globOff.AdguardRewritesDisabled {
		t.Fatal("expected AdguardRewritesDisabled=true when /control/rewrite/settings reports disabled")
	}

	// 10. Test() checks AdGuard and n.text redacts adguard_password.
	tr := n.Test(ctx)
	if !tr.OK || len(tr.Checks) == 0 || tr.Checks[0].Name != "AdGuard Home" {
		t.Fatalf("unexpected Test result: %+v", tr)
	}
	if strings.Contains(n.text("leaked synthetic-secret here"), "synthetic-secret") {
		t.Fatal("adguard_password was not redacted by n.text")
	}
}
