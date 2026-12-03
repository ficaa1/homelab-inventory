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
	"syscall"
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
	mu               sync.Mutex
	rewrites         []adguardRewrite
	globalEnabled    *bool
	user             string
	pass             string
	failAddDomain    string
	failDelDomain    string
	failListStatus   int
	acceptBeforeFail bool
	onAdd            func(adguardRewrite)
	addCallSequence  []string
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
		if f.failListStatus != 0 {
			http.Error(w, "injected list failure", f.failListStatus)
			return
		}
		json.NewEncoder(w).Encode(f.rewrites)
	case "POST /control/rewrite/add":
		var rw adguardRewrite
		if err := json.NewDecoder(r.Body).Decode(&rw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.addCallSequence = append(f.addCallSequence, "add:"+rw.Domain+"->"+rw.Answer)
		if f.onAdd != nil {
			f.onAdd(rw)
		}
		if f.failAddDomain != "" && rw.Domain == f.failAddDomain {
			if f.acceptBeforeFail {
				f.rewrites = append(f.rewrites, rw)
			}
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
			if f.acceptBeforeFail {
				next := make([]adguardRewrite, 0, len(f.rewrites))
				for _, cur := range f.rewrites {
					if cur.Domain == rw.Domain && cur.Answer == rw.Answer {
						continue
					}
					next = append(next, cur)
				}
				f.rewrites = next
			}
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
	if h, err := n.openValidatedGatewayMap(gw, true); err == nil {
		h.Close()
		t.Fatal("expected open over symlinked domains.map to fail")
	}
	// Intra-root symlink directory must also be rejected atomically via O_NOFOLLOW.
	realDir := filepath.Join(n.host.CacheDir(), redirectsSubDir, "otherdir")
	_ = os.MkdirAll(realDir, 0o755)
	gwDir := filepath.Join(n.host.CacheDir(), redirectsSubDir, gw.ID)
	_ = os.RemoveAll(gwDir)
	if err := os.Symlink(realDir, gwDir); err != nil {
		t.Fatal(err)
	}
	if h, err := n.openValidatedGatewayMap(gw, true); err == nil {
		h.Close()
		t.Fatal("expected open over symlinked gateway directory to fail")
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

func TestRedirectsEdgeCasesAndRecovery(t *testing.T) {
	ctx := context.Background()

	// A. Reversed duplicate order ([disabled, enabled]) must import enabled and never delete the live copy on Sync.
	t.Run("reversed duplicate order preserves live rewrite", func(t *testing.T) {
		dir := t.TempDir()
		en, dis := true, false
		ag := &fakeAdGuard{
			rewrites: []adguardRewrite{
				{Domain: "dup.example", Answer: "192.0.2.10", Enabled: &dis},
				{Domain: "dup.example", Answer: "192.0.2.10", Enabled: &en},
			},
		}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		resp, err := n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if err != nil || resp.Status != 200 {
			t.Fatalf("sync failed: %d %v %s", resp.Status, err, resp.Body)
		}
		foundLive := false
		for _, rw := range ag.rewrites {
			if rw.Domain == "dup.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
				foundLive = true
			}
		}
		if !foundLive {
			t.Fatalf("sync deleted live rewrite when disabled duplicate appeared first: %+v", ag.rewrites)
		}
	})

	// B. Interrupted batch add (accepted before timeout), interrupted delete (accepted before timeout),
	// multi-op journal preservation on partial Sync failure, and delete of a pending move destination.
	t.Run("write-ahead recovery and multi-op journal", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{acceptBeforeFail: true}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}

		// 1. Batch add times out AFTER AdGuard accepted first.example -> group must be preserved.
		ag.mu.Lock()
		ag.failAddDomain = "first.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{
			Method: "POST",
			Path:   "redirects",
			Body:   []byte(`{"domains":["first.example","second.example"],"gatewayIp":"192.0.2.10","group":"Media"}`),
		})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed batch add, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
		var ans redirectsAnswer
		json.Unmarshal(resp.Body, &ans)
		gotGroup := ""
		for _, r := range ans.Redirects {
			if r.Domain == "first.example" {
				gotGroup = r.Group
			}
		}
		if gotGroup != "Media" {
			t.Fatalf("expected group Media preserved after accepted-then-failed batch add, got %q (%+v)", gotGroup, ans.Redirects)
		}

		// 2. Direct delete times out AFTER AdGuard deleted -> Sync must NOT recreate it.
		ag.mu.Lock()
		ag.failDelDomain = "first.example"
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{
			Method: "DELETE",
			Path:   "redirects",
			Body:   []byte(`{"domain":"first.example","gatewayIp":"192.0.2.10"}`),
		})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed delete, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync after interrupted delete: %d %s", resp.Status, resp.Body)
		}
		for _, rw := range ag.rewrites {
			if rw.Domain == "first.example" {
				t.Fatalf("sync recreated deleted rewrite: %+v", ag.rewrites)
			}
		}

		// 3. Two pending moves where op[0] fails on Sync must preserve op[1], and deleting a move destination
		// must prune the pending move so Sync never recreates the deleted destination.
		ag.mu.Lock()
		ag.acceptBeforeFail = false
		ag.mu.Unlock()
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["m1.example","m2.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failDelDomain = "m1.example"
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"m1.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on move m1, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failDelDomain = "m2.example"
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"m2.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on move m2, got %d", resp.Status)
		}
		// Sync fails on m1 delete -> m2 op MUST remain in PendingOps!
		ag.mu.Lock()
		ag.failDelDomain = "m1.example"
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 when op[0] fails in sync, got %d", resp.Status)
		}
		sf, _, err := n.loadStoredState()
		if err != nil || len(sf.PendingOps) != 2 {
			t.Fatalf("expected both pending ops preserved after op[0] failure, got %d (%v)", len(sf.PendingOps), err)
		}

		// Delete m2's destination (192.0.2.11), then clear injected errors and run Sync:
		// m2 must NOT be recreated on 192.0.2.11, and old m1/m2 on 192.0.2.10 must be cleaned up!
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "DELETE", Path: "redirects", Body: []byte(`{"domain":"m2.example","gatewayIp":"192.0.2.11"}`)})
		if resp.Status != 200 {
			t.Fatalf("delete m2 destination: %d %s", resp.Status, resp.Body)
		}
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("final sync: %d %s", resp.Status, resp.Body)
		}
		for _, rw := range ag.rewrites {
			if rw.Domain == "m2.example" {
				t.Fatalf("m2.example should be absent on all gateways after delete+sync, got %+v", ag.rewrites)
			}
			if rw.Domain == "m1.example" && rw.Answer == "192.0.2.10" {
				t.Fatalf("m1.example old gateway rewrite should be removed after sync, got %+v", ag.rewrites)
			}
		}
	})

	// C. Sync stages domains.map BEFORE publishing DNS rewrites.
	t.Run("sync stages allowlist before DNS add", func(t *testing.T) {
		dir := t.TempDir()
		mapFile := gwMapPath(dir, "regiona")
		mapSeenBeforeDNS := false
		ag := &fakeAdGuard{
			onAdd: func(rw adguardRewrite) {
				if rw.Domain == "staged.example" {
					if b, err := os.ReadFile(mapFile); err == nil && strings.Contains(string(b), "staged.example 1;") {
						mapSeenBeforeDNS = true
					}
				}
			},
		}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		if err := n.saveStoredState(storedRedirectFile{
			Redirects: []storedRedirect{{Domain: "staged.example", GatewayIP: "192.0.2.10", Enabled: true, PendingSync: true}},
		}); err != nil {
			t.Fatal(err)
		}
		resp, err := n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if err != nil || resp.Status != 200 {
			t.Fatalf("sync failed: %d %v %s", resp.Status, err, resp.Body)
		}
		if !mapSeenBeforeDNS {
			t.Fatal("Sync published DNS rewrite before staging destination domains.map")
		}
	})

	// D. AdGuard 503 outage must never report DNS-only rules as active.
	t.Run("adguard 503 outage does not count DNS-only rules as active", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "DNSOnly=192.0.2.20",
		}); err != nil {
			t.Fatal(err)
		}
		resp, err := n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["outage.example"],"gatewayIp":"192.0.2.20"}`)})
		if err != nil || resp.Status != 200 {
			t.Fatalf("add failed: %d %v %s", resp.Status, err, resp.Body)
		}
		ag.mu.Lock()
		ag.failListStatus = http.StatusServiceUnavailable
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
		var ans redirectsAnswer
		json.Unmarshal(resp.Body, &ans)
		if ans.AdguardStatus != "unavailable" || ans.ActiveCount != 0 || len(ans.Redirects) != 1 || ans.Redirects[0].Status != "unavailable" {
			t.Fatalf("outage must not report active rules: %+v", ans)
		}
	})

	// E. Writer rejects >1 MiB redirect state before overwriting an existing readable snapshot.
	t.Run("state writer enforces 1 MiB cap", func(t *testing.T) {
		dir := t.TempDir()
		n := New(redirectTestHost{client: http.DefaultClient, dir: dir}).(*Network)
		small := storedRedirectFile{
			Redirects: []storedRedirect{{Domain: "ok.example", GatewayIP: "192.0.2.10", Enabled: true}},
		}
		if err := n.saveStoredState(small); err != nil {
			t.Fatalf("initial small save failed: %v", err)
		}
		huge := storedRedirectFile{Redirects: make([]storedRedirect, 0, 8000)}
		for i := 0; i < 8000; i++ {
			huge.Redirects = append(huge.Redirects, storedRedirect{
				Domain:    "d" + strings.Repeat("a", 30) + "-" + string(rune('a'+i%26)) + "-" + string(rune('a'+(i/26)%26)) + "-" + string(rune('a'+(i/676)%26)) + ".example",
				GatewayIP: "192.0.2.10",
				Group:     strings.Repeat("g", 60),
				Enabled:   true,
			})
		}
		if err := n.saveStoredState(huge); err == nil {
			t.Fatal("expected saveStoredState to reject >1 MiB snapshot")
		}
		loaded, _, err := n.loadStoredState()
		if err != nil || len(loaded.Redirects) != 1 || loaded.Redirects[0].Domain != "ok.example" {
			t.Fatalf("existing state should remain readable after oversized save rejection: %v %+v", err, loaded)
		}
	})

	// F. Unrelated add on source gateway after a failed move must keep the live pending source in domains.map.
	t.Run("unrelated add preserves live pending move source in allowlist", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["live.example"],"gatewayIp":"192.0.2.10"}`)})
		// Fail move before destination is published (source DNS stays live on 192.0.2.10).
		ag.mu.Lock()
		ag.failAddDomain = "live.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"live.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed move add, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.mu.Unlock()
		// Add an unrelated domain on RegionA (192.0.2.10): live.example MUST remain in RegionA's domains.map!
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["other.example"],"gatewayIp":"192.0.2.10"}`)})
		if resp.Status != 200 {
			t.Fatalf("unrelated add failed: %d %s", resp.Status, resp.Body)
		}
		b, err := os.ReadFile(gwMapPath(dir, "regiona"))
		if err != nil || !strings.Contains(string(b), "live.example 1;") || !strings.Contains(string(b), "other.example 1;") {
			t.Fatalf("expected live pending source preserved alongside unrelated add, got %q (%v)", string(b), err)
		}
	})

	// G. Re-adding a rule after a failed delete must prune the stale delete op so Sync does not delete the re-added rule.
	t.Run("re-add prunes stale delete journal entry", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["readd.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failDelDomain = "readd.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "DELETE", Path: "redirects", Body: []byte(`{"domain":"readd.example","gatewayIp":"192.0.2.10"}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed delete, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.addCallSequence = nil
		ag.mu.Unlock()
		// Re-add returns 200 and clears the stale delete op.
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["readd.example"],"gatewayIp":"192.0.2.10"}`)})
		if resp.Status != 200 {
			t.Fatalf("re-add failed: %d %s", resp.Status, resp.Body)
		}
		ag.mu.Lock()
		ag.addCallSequence = nil
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync failed: %d %s", resp.Status, resp.Body)
		}
		for _, call := range ag.addCallSequence {
			if strings.HasPrefix(call, "del:readd.example") {
				t.Fatalf("sync deleted freshly re-added redirect via stale delete op: %v", ag.addCallSequence)
			}
		}
	})

	// H. Pending move whose destination was claimed by another rewrite must not publish the conflict or remove the working source.
	t.Run("pending move respects destination conflicts on Sync", func(t *testing.T) {
		dir := t.TempDir()
		en := true
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["move.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failAddDomain = "dest.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"move.example","newDomain":"dest.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on interrupted rename+move, got %d", resp.Status)
		}
		// Another AdGuard rewrite claims dest.example -> 192.0.2.99.
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.rewrites = append(ag.rewrites, adguardRewrite{Domain: "dest.example", Answer: "192.0.2.99", Enabled: &en})
		ag.mu.Unlock()

		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync failed: %d %s", resp.Status, resp.Body)
		}
		hasSource, hasConflictingDest := false, false
		for _, rw := range ag.rewrites {
			if rw.Domain == "move.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
				hasSource = true
			}
			if rw.Domain == "dest.example" && rw.Answer == "192.0.2.11" {
				hasConflictingDest = true
			}
		}
		if !hasSource || hasConflictingDest {
			t.Fatalf("sync should preserve working source and skip conflicting destination, got %+v", ag.rewrites)
		}
		b, _ := os.ReadFile(gwMapPath(dir, "regiona"))
		if !strings.Contains(string(b), "move.example 1;") {
			t.Fatalf("expected working source preserved in RegionA allowlist, got %q", string(b))
		}
	})

	// I. Sync must not recreate DNS rewrites for a retired/removed gateway.
	t.Run("sync ignores retired gateways", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10, Retired=192.0.2.99",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["oldgw.example"],"gatewayIp":"192.0.2.99"}`)})
		// Retire 192.0.2.99 and remove its rewrite in AdGuard.
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10",
		}); err != nil {
			t.Fatal(err)
		}
		ag.mu.Lock()
		ag.rewrites = nil
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync failed: %d %s", resp.Status, resp.Body)
		}
		if len(ag.rewrites) != 0 {
			t.Fatalf("sync recreated DNS rewrite for retired gateway: %+v", ag.rewrites)
		}
	})

	// J. FIFO in place of domains.map must fail immediately without blocking.
	t.Run("FIFO at domains.map fails without blocking", func(t *testing.T) {
		dir := t.TempDir()
		fifoPath := gwMapPath(dir, "regiona")
		if err := os.MkdirAll(filepath.Dir(fifoPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Skipf("mkfifo unsupported: %v", err)
		}
		n := New(redirectTestHost{client: http.DefaultClient, dir: dir}).(*Network)
		gw := redirectGateway{ID: "regiona", Name: "RegionA", IP: "192.0.2.10", Allowlist: true}
		done := make(chan error, 1)
		go func() {
			h, err := n.openValidatedGatewayMap(gw, true)
			if h != nil {
				h.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected FIFO at domains.map to be rejected")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("openValidatedGatewayMap blocked on FIFO")
		}
	})

	// K. Retiring either destination or source gateway during an interrupted move must not break live routing or publish duplicates.
	t.Run("retired gateway during interrupted move", func(t *testing.T) {
		// K1: Destination retired before publish -> Sync must keep working source DNS + allowlist and keep journal entry.
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["retdest.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failAddDomain = "retdest.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"retdest.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on interrupted move, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.mu.Unlock()
		// Retire RegionB (destination).
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync with retired dest failed: %d %s", resp.Status, resp.Body)
		}
		sourceAlive := false
		for _, rw := range ag.rewrites {
			if rw.Domain == "retdest.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
				sourceAlive = true
			}
		}
		if !sourceAlive {
			t.Fatalf("sync deleted working source when destination was retired: %+v", ag.rewrites)
		}
		b, _ := os.ReadFile(gwMapPath(dir, "regiona"))
		if !strings.Contains(string(b), "retdest.example 1;") {
			t.Fatalf("sync removed working source from allowlist when destination was retired: %q", string(b))
		}
		sf, _, _ := n.loadStoredState()
		if len(sf.PendingOps) != 1 {
			t.Fatalf("expected pending op preserved when destination retired, got %+v", sf.PendingOps)
		}

		// K2: Source retired while still answering -> Sync must NOT publish a conflicting second answer.
		dir2 := t.TempDir()
		ag2 := &fakeAdGuard{}
		srv2 := httptest.NewServer(ag2)
		defer srv2.Close()
		n2 := New(redirectTestHost{client: srv2.Client(), dir: dir2}).(*Network)
		if err := n2.Configure(plugin.Config{
			"adguard_url":           srv2.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n2.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["retsrc.example"],"gatewayIp":"192.0.2.10"}`)})
		ag2.mu.Lock()
		ag2.failAddDomain = "retsrc.example"
		ag2.mu.Unlock()
		resp, _ = n2.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"retsrc.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on interrupted move, got %d", resp.Status)
		}
		ag2.mu.Lock()
		ag2.failAddDomain = ""
		ag2.mu.Unlock()
		// Retire RegionA (source) while 192.0.2.10 still answers in AdGuard.
		if err := n2.Configure(plugin.Config{
			"adguard_url":           srv2.URL,
			"vpn_redirect_gateways": "RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		resp, _ = n2.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync with retired source failed: %d %s", resp.Status, resp.Body)
		}
		for _, rw := range ag2.rewrites {
			if rw.Domain == "retsrc.example" && rw.Answer == "192.0.2.11" {
				t.Fatalf("sync published conflicting destination while retired source still answers: %+v", ag2.rewrites)
			}
		}
	})

	// L. Chained edit A -> B -> C after failed A -> B must not delete A before C is published.
	t.Run("chained edit A->B->C keeps working A until C publishes", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["a.example"],"gatewayIp":"192.0.2.10"}`)})
		// A -> B fails before B is published.
		ag.mu.Lock()
		ag.failAddDomain = "b.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"a.example","newDomain":"b.example","gatewayIp":"192.0.2.10","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on A->B, got %d", resp.Status)
		}
		// Edit pending B -> C, also fails before C is published.
		ag.mu.Lock()
		ag.failAddDomain = "c.example"
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"b.example","newDomain":"c.example","gatewayIp":"192.0.2.10","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on B->C, got %d", resp.Status)
		}
		// Sync while C still fails: A MUST remain live!
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 when C still fails on sync, got %d", resp.Status)
		}
		aAlive := false
		for _, rw := range ag.rewrites {
			if rw.Domain == "a.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
				aAlive = true
			}
		}
		if !aAlive {
			t.Fatalf("sync deleted working rewrite a.example before c.example published: %+v", ag.rewrites)
		}
		// Now allow C to succeed: Sync publishes C and cleans up A.
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync once C succeeds failed: %d %s", resp.Status, resp.Body)
		}
		hasA, hasC := false, false
		for _, rw := range ag.rewrites {
			if rw.Domain == "a.example" {
				hasA = true
			}
			if rw.Domain == "c.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
				hasC = true
			}
		}
		if hasA || !hasC {
			t.Fatalf("expected c.example live and a.example removed after sync, got %+v", ag.rewrites)
		}
	})

	// M. Partial batch add failing on first domain must preserve prior pending delete for unattempted second domain.
	t.Run("partial batch rollback preserves pending delete for unattempted domain", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["pendel.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failDelDomain = "pendel.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "DELETE", Path: "redirects", Body: []byte(`{"domain":"pendel.example","gatewayIp":"192.0.2.10"}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed delete, got %d", resp.Status)
		}
		// Batch add ["failfirst.example", "pendel.example"] fails on first domain -> pendel.example is unattempted,
		// so its pending delete MUST remain in PendingOps.
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.failAddDomain = "failfirst.example"
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["failfirst.example","pendel.example"],"gatewayIp":"192.0.2.10"}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on batch add, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync failed: %d %s", resp.Status, resp.Body)
		}
		for _, rw := range ag.rewrites {
			if rw.Domain == "pendel.example" {
				t.Fatalf("sync re-imported pendel.example after unattempted batch cancelled its delete op: %+v", ag.rewrites)
			}
		}
	})

	// N. DNS-only delete applied before error exposes PendingOpsCount so the UI renders Sync now.
	t.Run("accepted-then-failed DNS-only delete reports PendingOpsCount", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{acceptBeforeFail: true}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "DNSOnly=192.0.2.20",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["gone.example"],"gatewayIp":"192.0.2.20"}`)})
		ag.mu.Lock()
		ag.failDelDomain = "gone.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "DELETE", Path: "redirects", Body: []byte(`{"domain":"gone.example","gatewayIp":"192.0.2.20"}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on accepted-then-failed delete, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "GET", Path: "redirects"})
		var ans redirectsAnswer
		json.Unmarshal(resp.Body, &ans)
		if ans.PendingOpsCount != 1 {
			t.Fatalf("expected PendingOpsCount=1 so UI displays Sync now, got %+v", ans)
		}
	})

	// O. Retrying an interrupted rename A -> B via Add must not demote A->B into a standalone delete(A) before B publishes.
	t.Run("retrying interrupted rename via Add keeps working source A", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["src.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failAddDomain = "dst.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"src.example","newDomain":"dst.example","gatewayIp":"192.0.2.10","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on interrupted rename, got %d", resp.Status)
		}
		// User retries dst.example through Add while dst.example still fails.
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["dst.example"],"gatewayIp":"192.0.2.10"}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed add retry, got %d", resp.Status)
		}
		// Sync while dst.example still fails: src.example MUST remain live!
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 when dst.example still fails on sync, got %d", resp.Status)
		}
		srcAlive := false
		for _, rw := range ag.rewrites {
			if rw.Domain == "src.example" && rw.Answer == "192.0.2.10" && rw.isEnabled() {
				srcAlive = true
			}
		}
		if !srcAlive {
			t.Fatalf("sync deleted working src.example before dst.example published: %+v", ag.rewrites)
		}
	})

	// P. Pausing a partially completed move (B published, deleting A failed) must delete BOTH B and A.
	t.Run("pausing partially completed move deletes both destination and carried source", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist, RegionB=192.0.2.11:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["half.example"],"gatewayIp":"192.0.2.10"}`)})
		ag.mu.Lock()
		ag.failDelDomain = "half.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"half.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 when old delete failed, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.mu.Unlock()
		// Now pause half.example on 192.0.2.11 -> BOTH 192.0.2.11 AND carried 192.0.2.10 must be deleted!
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"half.example","gatewayIp":"192.0.2.11","enabled":false}`)})
		if resp.Status != 200 {
			t.Fatalf("pause partially moved redirect failed: %d %s", resp.Status, resp.Body)
		}
		if len(ag.rewrites) != 0 {
			t.Fatalf("expected both destination and carried source deleted on pause, got %+v", ag.rewrites)
		}
	})

	// Q. Chaining a move across 3 gateways with the same hostname must not return 409.
	t.Run("chained three-gateway move with same hostname succeeds", func(t *testing.T) {
		dir := t.TempDir()
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "GwA=192.0.2.10:allowlist, GwB=192.0.2.11:allowlist, GwC=192.0.2.12:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["same.example"],"gatewayIp":"192.0.2.10"}`)})
		// GwA -> GwB fails before publishing GwB.
		ag.mu.Lock()
		ag.failAddDomain = "same.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"same.example","gatewayIp":"192.0.2.10","newGatewayIp":"192.0.2.11","enabled":true}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on GwA->GwB, got %d", resp.Status)
		}
		ag.mu.Lock()
		ag.failAddDomain = ""
		ag.mu.Unlock()
		// Edit pending GwB rule to GwC: must succeed (not 409!) and clean up GwA.
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"same.example","gatewayIp":"192.0.2.11","newGatewayIp":"192.0.2.12","enabled":true}`)})
		if resp.Status != 200 {
			t.Fatalf("chained three-gateway move failed: %d %s", resp.Status, resp.Body)
		}
		if len(ag.rewrites) != 1 || ag.rewrites[0].Answer != "192.0.2.12" {
			t.Fatalf("expected only GwC rewrite active after chained move, got %+v", ag.rewrites)
		}
	})

	// R. Sync must still execute a pending pause even when an unrelated AdGuard answer exists for the same domain.
	t.Run("sync completes pending pause despite unrelated AdGuard answer", func(t *testing.T) {
		dir := t.TempDir()
		en := true
		ag := &fakeAdGuard{}
		srv := httptest.NewServer(ag)
		defer srv.Close()
		n := New(redirectTestHost{client: srv.Client(), dir: dir}).(*Network)
		if err := n.Configure(plugin.Config{
			"adguard_url":           srv.URL,
			"vpn_redirect_gateways": "RegionA=192.0.2.10:allowlist",
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects", Body: []byte(`{"domains":["pauseme.example"],"gatewayIp":"192.0.2.10"}`)})
		// Fail pause on delete.
		ag.mu.Lock()
		ag.failDelDomain = "pauseme.example"
		ag.mu.Unlock()
		resp, _ := n.API(ctx, plugin.APIRequest{Method: "PUT", Path: "redirects", Body: []byte(`{"domain":"pauseme.example","gatewayIp":"192.0.2.10","enabled":false}`)})
		if resp.Status != 502 {
			t.Fatalf("expected 502 on failed pause, got %d", resp.Status)
		}
		// Another unrelated AdGuard rewrite exists for pauseme.example -> 192.0.2.99.
		ag.mu.Lock()
		ag.failDelDomain = ""
		ag.rewrites = append(ag.rewrites, adguardRewrite{Domain: "pauseme.example", Answer: "192.0.2.99", Enabled: &en})
		ag.mu.Unlock()
		resp, _ = n.API(ctx, plugin.APIRequest{Method: "POST", Path: "redirects/sync", Body: []byte(`{}`)})
		if resp.Status != 200 {
			t.Fatalf("sync after failed pause: %d %s", resp.Status, resp.Body)
		}
		hasManaged, hasUnrelated := false, false
		for _, rw := range ag.rewrites {
			if rw.Domain == "pauseme.example" && rw.Answer == "192.0.2.10" {
				hasManaged = true
			}
			if rw.Domain == "pauseme.example" && rw.Answer == "192.0.2.99" {
				hasUnrelated = true
			}
		}
		if hasManaged || !hasUnrelated {
			t.Fatalf("expected managed rewrite deleted and unrelated answer untouched, got %+v", ag.rewrites)
		}
	})
}
