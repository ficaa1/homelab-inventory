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
	failDelDomain   string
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
	case "PUT /control/rewrite/update":
		var u adguardRewriteUpdate
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.addCallSequence = append(f.addCallSequence, "upd:"+u.Target.Domain+"->"+u.Update.Answer)
		for i, cur := range f.rewrites {
			if cur.Domain == u.Target.Domain && cur.Answer == u.Target.Answer {
				f.rewrites[i] = u.Update
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		http.Error(w, "not found", http.StatusBadRequest)
	case "POST /control/rewrite/delete":
		var rw adguardRewrite
		if err := json.NewDecoder(r.Body).Decode(&rw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.addCallSequence = append(f.addCallSequence, "del:"+rw.Domain+"->"+rw.Answer)
		if f.failDelDomain != "" && rw.Domain == f.failDelDomain {
			http.Error(w, "injected delete failure", http.StatusInternalServerError)
			return
		}
		// Match real AdGuard Home rewritehttp.go: delete matches exact domain and answer regardless of enabled flag.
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

func gwMapPath(cacheDir, gwID string) string {
	return filepath.Join(cacheDir, redirectsSubDir, gwID, mapFileBaseName)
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
		"RegionA=192.0.2.10:/etc/nginx/domains.map",
		"RegionA=192.0.2.10:other",
		"RegionA=192.0.2.10,Dup=192.0.2.10",
		"Region A=192.0.2.10,region-a=192.0.2.11",
		"../escape=192.0.2.10",
	} {
		if _, err := parseRedirectGateways(bad); err == nil {
			t.Errorf("expected gateway config %q to fail", bad)
		}
	}
	gws, err := parseRedirectGateways("RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11")
	if err != nil || len(gws) != 2 || gws[0].IP != "192.0.2.10" || !gws[0].Allowlist || gws[1].Allowlist {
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

func TestMapParserSymlinkAndPreMutationProtection(t *testing.T) {
	cacheDir := t.TempDir()
	ag := &fakeAdGuard{user: "admin", pass: "synthetic-secret"}
	srv := httptest.NewServer(ag)
	defer srv.Close()

	n := New(redirectTestHost{client: srv.Client(), dir: cacheDir}).(*Network)
	if err := n.Configure(plugin.Config{
		"adguard_url":           srv.URL,
		"adguard_user":          "admin",
		"adguard_password":      "synthetic-secret",
		"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
	}); err != nil {
		t.Fatal(err)
	}
	gw := n.redirectGateways[0]
	mapA := gwMapPath(cacheDir, gw.ID)
	if err := os.MkdirAll(filepath.Dir(mapA), 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid map with inline comments + receipt check.
	if err := os.WriteFile(mapA, []byte("# header\nmedia.example 1; # inline comment\n*.media.example 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := n.readGatewayMap(gw)
	if err != nil || !res.domains["media.example"] || !res.domains["*.media.example"] || res.applied {
		t.Fatalf("unexpected map parse result: %+v %v", res, err)
	}
	writeAppliedReceipt(t, mapA)
	res, err = n.readGatewayMap(gw)
	if err != nil || !res.applied {
		t.Fatalf("expected applied=true with matching receipt, got %+v %v", res, err)
	}

	// Unsupported leading-dot entry must be refused BEFORE mutating AdGuard or overwriting the file.
	unsupported := []byte(".media.example 1;\n")
	if err := os.WriteFile(mapA, unsupported, 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err := n.API(context.Background(), plugin.APIRequest{
		Method: "POST",
		Path:   "redirects",
		Body:   []byte(`{"domains":["safe.example"],"gatewayIp":"192.0.2.10"}`),
	})
	if err != nil || resp.Status != 409 {
		t.Fatalf("expected 409 refusing to overwrite unsupported map, got %d %v", resp.Status, err)
	}
	gotBytes, _ := os.ReadFile(mapA)
	if string(gotBytes) != string(unsupported) || len(ag.rewrites) != 0 {
		t.Fatalf("unsupported map or AdGuard was mutated: map=%q rewrites=%v", gotBytes, ag.rewrites)
	}

	// Symlinked domains.map inside CacheDir must also be rejected.
	outside := filepath.Join(t.TempDir(), "outside.map")
	_ = os.WriteFile(outside, []byte("media.example 1;\n"), 0o644)
	_ = os.Remove(mapA)
	if err := os.Symlink(outside, mapA); err != nil {
		t.Fatal(err)
	}
	if err := n.writeGatewayMap(gw, []string{"media.example"}); err == nil {
		t.Fatal("expected write over symlinked domains.map to fail")
	}
}

func TestRedirectsLifecycleFailuresAndDuplicates(t *testing.T) {
	dir := t.TempDir()
	mapFile := gwMapPath(dir, "regiona")
	mapFile2 := gwMapPath(dir, "regionb")
	if err := os.MkdirAll(filepath.Dir(mapFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(mapFile2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapFile, []byte("# initial\nmedia.example 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapFile2, []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	en, dis := true, false
	ag := &fakeAdGuard{
		user: "admin",
		pass: "synthetic-secret",
		rewrites: []adguardRewrite{
			{Domain: "*.internal.example", Answer: "192.0.2.99"},
			{Domain: "media.example", Answer: "192.0.2.10", Enabled: &en},
			{Domain: "media.example", Answer: "192.0.2.10", Enabled: &dis}, // duplicate disabled alongside live enabled copy
			{Domain: "*.media.example", Answer: "192.0.2.10"},
			{Domain: "bad;injection.example", Answer: "192.0.2.10"},
			{Domain: "disabled.example", Answer: "192.0.2.10", Enabled: &dis},
		},
	}
	srv := httptest.NewServer(ag)
	defer srv.Close()

	n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
	if err := n.Configure(plugin.Config{
		"adguard_url":           srv.URL,
		"adguard_user":          "admin",
		"adguard_password":      "synthetic-secret",
		"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
	}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Initial GET skips invalid upstream hostname with diagnostic, detects drift on *.media.example.
	resp, err := n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	if err != nil || resp.Status != 200 {
		t.Fatalf("GET redirects: %d %v %s", resp.Status, err, resp.Body)
	}
	var initial redirectsAnswer
	json.Unmarshal(resp.Body, &initial)
	if !initial.Configured || initial.AdguardStatus != "ok" || len(initial.Redirects) != 3 || initial.DriftCount != 1 || initial.PausedCount != 1 {
		t.Fatalf("unexpected initial state: %+v", initial)
	}

	// 2. Sync preserves the live media.example rewrite even though a disabled duplicate existed alongside it.
	resp, err = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
	if err != nil || resp.Status != 200 {
		t.Fatalf("POST sync: %d %v %s", resp.Status, err, resp.Body)
	}
	var synced redirectsAnswer
	json.Unmarshal(resp.Body, &synced)
	// Without reload receipt yet, rules are Pending (not Active) and MapStatus is pending.
	if synced.DriftCount != 0 || synced.PendingCount != 2 || synced.ActiveCount != 0 || synced.Gateways[0].MapStatus != "pending" {
		t.Fatalf("expected pending reload state before receipt, got %+v", synced)
	}
	// Verify media.example remained enabled in AdGuard (was NOT deleted!).
	liveMedia := false
	for _, rw := range ag.rewrites {
		if rw.Domain == "media.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
			liveMedia = true
		}
	}
	if !liveMedia {
		t.Fatalf("live media.example rewrite was lost when disabled duplicate existed: %+v", ag.rewrites)
	}

	// Once reload receipt matches SHA-256, rules become Active and MapStatus becomes synced.
	writeAppliedReceipt(t, mapFile)
	resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	json.Unmarshal(resp.Body, &synced)
	if synced.ActiveCount != 2 || synced.PendingCount != 0 || synced.Gateways[0].MapStatus != "synced" {
		t.Fatalf("expected active/synced after receipt, got %+v", synced)
	}

	// 3. Re-enabling a unique disabled rule currently present in AdGuard uses PUT /control/rewrite/update cleanly.
	ag.mu.Lock()
	ag.rewrites = append(ag.rewrites, adguardRewrite{Domain: "disabled.example", Answer: "192.0.2.10", Enabled: &dis})
	ag.addCallSequence = nil
	ag.mu.Unlock()
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"disabled.example","gatewayIp":"192.0.2.10","enabled":true}`),
	})
	if err != nil || resp.Status != 200 {
		t.Fatalf("PUT enable disabled rule: %d %v %s", resp.Status, err, resp.Body)
	}
	if len(ag.addCallSequence) == 0 || !strings.HasPrefix(ag.addCallSequence[0], "upd:disabled.example") {
		t.Fatalf("expected /control/rewrite/update for unique disabled rule, got %v", ag.addCallSequence)
	}

	// 4. Interrupted batch add preserves the first domain's group cleanly.
	ag.mu.Lock()
	ag.failAddDomain = "second.example"
	ag.mu.Unlock()
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "POST",
		Path:   "redirects",
		Body:   []byte(`{"domains":["first.example","second.example"],"gatewayIp":"192.0.2.10","group":"Group A"}`),
	})
	if err != nil || resp.Status != 502 {
		t.Fatalf("expected 502 on interrupted batch add, got %d %v", resp.Status, err)
	}
	ag.mu.Lock()
	ag.failAddDomain = ""
	ag.mu.Unlock()
	resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	var afterBatch redirectsAnswer
	json.Unmarshal(resp.Body, &afterBatch)
	foundFirst := false
	for _, r := range afterBatch.Redirects {
		if r.Domain == "first.example" && r.Group == "Group A" {
			foundFirst = true
		}
	}
	if !foundFirst {
		t.Fatalf("earlier applied domain lost its group after interrupted batch: %+v", afterBatch.Redirects)
	}

	// 5. Failed delete during cross-gateway move: pending op persists, GET does NOT re-import old key, and Sync completes cleanup cleanly.
	ag.mu.Lock()
	ag.failDelDomain = "first.example"
	ag.mu.Unlock()
	resp, err = n.API(ctx, plugin.APIRequest{
		Method: "PUT",
		Path:   "redirects",
		Body:   []byte(`{"domain":"first.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","group":"Group B","enabled":true}`),
	})
	if err != nil || resp.Status != 502 {
		t.Fatalf("expected 502 on failed delete during move, got %d %v", resp.Status, err)
	}
	ag.mu.Lock()
	ag.failDelDomain = ""
	ag.mu.Unlock()
	// Sync reconciles the pending op: deletes old 192.0.2.10 rewrite, keeps 192.0.2.11, updates both maps, and clears drift!
	resp, err = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
	if err != nil || resp.Status != 200 {
		t.Fatalf("POST sync after failed move delete: %d %v %s", resp.Status, err, resp.Body)
	}
	var afterMoveSync redirectsAnswer
	json.Unmarshal(resp.Body, &afterMoveSync)
	if afterMoveSync.DriftCount != 0 {
		t.Fatalf("expected 0 drift after sync completed interrupted move, got %+v", afterMoveSync)
	}
	for _, rw := range ag.rewrites {
		if rw.Domain == "first.example" && rw.Answer == "192.0.2.10" {
			t.Fatalf("old rewrite still present after sync cleanup: %+v", ag.rewrites)
		}
	}

	// 6. Global AdGuard rewrites disabled: enabled rules are NOT counted as Active.
	off := false
	ag.mu.Lock()
	ag.globalEnabled = &off
	ag.mu.Unlock()
	writeAppliedReceipt(t, mapFile)
	writeAppliedReceipt(t, mapFile2)
	resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
	var globOff redirectsAnswer
	json.Unmarshal(resp.Body, &globOff)
	if !globOff.AdguardRewritesDisabled || globOff.ActiveCount != 0 {
		t.Fatalf("globally disabled rewrites must not count as active: %+v", globOff)
	}

	// 7. Secret redaction check.
	if strings.Contains(n.text("leaked synthetic-secret here"), "synthetic-secret") {
		t.Fatal("adguard_password was not redacted by n.text")
	}
}
