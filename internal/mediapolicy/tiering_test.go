//go:build linux

package mediapolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/archivetier"
	"github.com/ficaa1/homelab-inventory/internal/mediapolicy/tieringapi"
)

const tierMovie = `{"kind":"radarr","id":1}`
const tierSettings = `{"enabled":true,"startBelowGB":200,"stopAtGB":300,"idleDays":14,"unplayedDays":30,"start":"00:00","end":"00:00","requestedBy":"Operator"}`

type tierFixture struct {
	t                                  *testing.T
	svc                                *Service
	root                               string
	now                                time.Time
	fast, slow                         int64
	puts, historyReads                 int
	movedMu                            sync.Mutex
	moved                              map[string]bool
	history, activity, queue, commands string
	oldPath, fail, series, mountsDown  bool
	before                             func(*http.Request) (int, string)
}

func makeTier(t *testing.T) *tierFixture {
	t.Helper()
	root := t.TempDir()
	st, err := OpenStore(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	c.Tiering = TieringConfig{Enabled: true, FastName: "Fast", SlowName: "Slow", SlowMinFreeGB: 500, Roots: map[string]TierRoots{
		"radarr": {From: "/fast/movies", To: "/slow/movies"}, "sonarr": {From: "/fast/series", To: "/slow/series"}},
		Mounts: []archivetier.MountMapping{{AppRoot: "/fast", LocalRoot: root + "/fast"}, {AppRoot: "/slow", LocalRoot: root + "/slow"}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Archive.PlexKeys = map[string]string{"radarr:1": "101", "sonarr:2": "202"}
	s := &Service{Store: st, Config: c, LibraryClients: map[string]*archivetier.Client{}, TierPlex: archivetier.NewPlex("http://plex.test", "fixture")}
	t.Cleanup(func() {
		s.stopTierRefresh()
		s.Store.Close()
	})
	f := &tierFixture{t: t, svc: s, root: root, now: time.Now().UTC(), fast: 190 * archivetier.GB, slow: 600 * archivetier.GB,
		moved: map[string]bool{}, history: `{"recordsFiltered":0,"data":[]}`, activity: `{"stream_count":0,"sessions":[]}`, queue: "[]", commands: "[]"}
	for _, kind := range tierKinds {
		a := archivetier.NewClient(kind, "http://"+kind+".test", "fixture", true)
		a.HTTP = &http.Client{Transport: f}
		a.Safety = c.Archive
		s.LibraryClients[kind] = a
		for _, dir := range []string{c.Tiering.Roots[kind].From, c.Tiering.Roots[kind].To} {
			if err := os.MkdirAll(root+dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.TierPlex.HTTP = &http.Client{Transport: f}
	s.tier.volume = func(path string) (archivetier.Volume, error) {
		if f.mountsDown {
			return archivetier.Volume{}, errors.New("fixture disk unavailable")
		}
		v, err := (archivetier.LocalFilesystem{}).Volume(path)
		v.ReadOnly, v.Total, v.Free = true, 2000*archivetier.GB, f.fast
		if strings.HasPrefix(path, root+"/slow/") {
			v.Device++
			v.Free = f.slow
		}
		return v, err
	}
	f.write("/fast/movies/Movie/video.mkv", "data")
	f.write("/fast/movies/Movie/en.srt", "hi")
	f.write("/fast/series/Show/S1/1.mkv", "1234")
	return f
}

func (f *tierFixture) write(p, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.root+p), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.root+p, []byte(content), 0600); err != nil {
		f.t.Fatal(err)
	}
}
func (f *tierFixture) restart() {
	f.t.Helper()
	f.waitPreview()
	s := f.svc
	dir := s.Store.dir
	s.Store.Close()
	st, err := OpenStore(dir)
	if err != nil {
		f.t.Fatal(err)
	}
	s.Store = st
	s.tier.cache = nil
}

func (f *tierFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	response := func(code int, body string) *http.Response {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}
	}
	if f.before != nil {
		if code, body := f.before(r); code != 0 {
			return response(code, body), nil
		}
	}
	if r.Context().Err() != nil {
		return nil, r.Context().Err()
	}
	kind := strings.TrimSuffix(r.URL.Host, ".test")
	path := strings.TrimPrefix(r.URL.Path, "/api/v3")
	id, name, folder := 1, "Movie", "/movies/Movie"
	if kind == "sonarr" {
		id, name, folder = 2, "Show", "/series/Show"
	}
	root := "/fast"
	f.movedMu.Lock()
	if f.moved[kind] {
		root = "/slow"
	}
	f.movedMu.Unlock()
	code, body := 200, "[]"
	switch path {
	case "/api/v2":
		data := "[]"
		switch r.URL.Query().Get("cmd") {
		case "get_history":
			f.historyReads++
			data = f.history
		case "get_activity":
			data = f.activity
		case "get_library_names":
		default:
			f.t.Fatalf("unknown Plex read")
		}
		body = `{"response":{"result":"success","data":` + data + "}}"
	case "/system/status":
		body = fmt.Sprintf(`{"appName":%q,"version":%q}`, strings.ToUpper(kind[:1])+kind[1:], f.svc.Config.Archive.ReviewedVersions[kind])
	case "/tag":
	case "/movie":
		body = fmt.Sprintf(`[{"id":1,"title":"Movie","year":2001,"added":"2020-01-01T00:00:00Z","tags":[],"path":"%s/movies/Movie/","movieFile":{"id":10,"path":"%s/movies/Movie/video.mkv","size":4,"dateAdded":"2021-01-01T00:00:00Z"}}]`, root, root)
	case "/series":
		if f.series {
			body = fmt.Sprintf(`[{"id":2,"title":"Show","added":"2020-01-01T00:00:00Z","tags":[],"path":"%s/series/Show","statistics":{"sizeOnDisk":4}}]`, root)
		}
	case "/episodefile":
		body = fmt.Sprintf(`[{"id":20,"path":"%s/series/Show/S1/1.mkv","size":4,"dateAdded":"2022-01-01T00:00:00Z"}]`, root)
	case "/movie/1", "/series/2":
		body = fmt.Sprintf(`{"id":%d,"path":%q}`, id, root+folder)
	case "/queue":
		n := 0
		if f.queue != "[]" {
			n = 1
		}
		body = fmt.Sprintf(`{"page":1,"pageSize":100,"totalRecords":%d,"records":%s}`, n, f.queue)
	case "/command":
		body = f.commands
	case "/movie/editor", "/series/editor":
		var req struct {
			MoveFiles           bool
			RootFolderPath      string
			MovieIDs, SeriesIDs []int
		}
		if r.Method != "PUT" || json.NewDecoder(r.Body).Decode(&req) != nil || !req.MoveFiles || req.RootFolderPath != f.svc.Config.Tiering.Roots[kind].To || len(req.MovieIDs)+len(req.SeriesIDs) != 1 {
			f.t.Fatal("unsafe editor request")
		}
		state := f.svc.Store.Snapshot()
		if state.Tiering.Job == nil || state.Tiering.Job.Title != name || state.Leases[archivetier.TitleKey(kind, id)].Owner != "tiering" {
			f.t.Fatal("write without job and lease")
		}
		f.puts++
		if f.fail {
			code = 500
		} else if !f.oldPath {
			f.movedMu.Lock()
			f.moved[kind] = true
			f.movedMu.Unlock()
		}
	default:
		f.t.Fatalf("unexpected request %s", path)
	}
	return response(code, body), nil
}

func (f *tierFixture) request(action, body string, want int) tierView {
	f.t.Helper()
	method := "POST"
	if action == "" || strings.HasPrefix(action, "?") {
		method = "GET"
	} else if action == "/settings" {
		method = "PUT"
	}
	w := f.serve(context.Background(), method, action, body)
	if w.Code != want {
		f.t.Fatalf("%s status %d want %d: %s", action, w.Code, want, w.Body.String())
	}
	var view tierView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		f.t.Fatal(err)
	}
	return view
}

func (f *tierFixture) serve(ctx context.Context, method, action, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, method, "/tiering"+action, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	f.svc.Handler("fixture").ServeHTTP(w, r)
	return w
}

func (f *tierFixture) waitPreview() {
	f.t.Helper()
	w := &f.svc.tier
	w.cacheMu.Lock()
	done := w.refreshDone
	w.cacheMu.Unlock()
	if done != nil {
		<-done
	}
}

func (f *tierFixture) preview() tierView {
	f.request("", "", 200)
	f.waitPreview()
	return f.request("", "", 200)
}

func (f *tierFixture) tick(d time.Duration) tierState {
	f.t.Helper()
	if err := f.svc.tierTick(context.Background(), f.now.Add(d)); err != nil {
		f.t.Fatal(err)
	}
	return f.svc.Store.Snapshot().Tiering
}

func TestTierSelection(t *testing.T) {
	f := makeTier(t)
	f.series = true
	v := f.preview()
	if len(v.Candidates) != 2 || v.Candidates[0].ID != 1 || v.Candidates[0].SizeBytes != 6 || !v.Candidates[1].Next || v.Candidates[1].Since.Year() != 2022 {
		t.Fatalf("bad preview %+v", v)
	}
	f.request("", "", 200)
	if f.historyReads != 1 {
		t.Fatal("preview not cached")
	}
	scan := &tierScan{fast: tierDisk{FreeBytes: 300*archivetier.GB - 4}, slow: v.Slow}
	for i, age := range []int{45, 50, 45, 14, 30} {
		fact := tierFact{tierTitle: tierTitle{tierEntry: tierEntry{Kind: "radarr", ID: i + 1, SizeBytes: int64(i + 1)}}}
		at := f.now.AddDate(0, 0, -age)
		if i%2 == 0 {
			fact.added = at
		} else {
			fact.played = at
		}
		scan.rows = append(scan.rows, fact)
	}
	v = f.svc.tierView(scan, f.now)
	if len(v.Candidates) != 3 || v.Candidates[0].ID != 2 || v.Candidates[0].LastPlayed == nil || v.Candidates[1].ID != 3 || !v.Candidates[1].Next || v.Candidates[2].Next || len(v.Skipped) != 2 || v.Skipped[0].Reason != "Recently played" || v.Skipped[1].Reason != "New" {
		t.Fatalf("wrong ranking %+v", v)
	}
}

func TestTierRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		setup        func(*tierFixture)
	}{
		{"identity", "Play history unknown", func(f *tierFixture) { delete(f.svc.Config.Archive.PlexKeys, "radarr:1") }},
		{"history", "Play history unknown", func(f *tierFixture) { f.history = `{"recordsFiltered":1,"data":[]}` }},
		{"activity", "Playing", func(f *tierFixture) {
			f.activity = `{"stream_count":1,"sessions":[{"rating_key":"101","media_type":"movie"}]}`
		}},
		{"queue", "Downloading", func(f *tierFixture) { f.queue = `[{"id":10,"movieId":1,"seriesId":2}]` }},
		{"command", "Busy", func(f *tierFixture) {
			f.commands = `[{"id":4,"status":"started","name":"RefreshMovie","body":{"movieId":1}}]`
		}},
		{"destination", "Already on Slow", func(f *tierFixture) { f.write("/slow/movies/Movie/conflict", "x") }},
		{"hardlink", "Seeding", func(f *tierFixture) {
			if err := os.Link(f.root+"/fast/movies/Movie/en.srt", f.root+"/hardlink"); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"lease", "Busy", func(f *tierFixture) {
			release, err := f.svc.Store.Acquire("radarr:1", "archive")
			if err != nil {
				f.t.Fatal(err)
			}
			f.t.Cleanup(release)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := makeTier(t)
			tc.setup(f)
			v := f.preview()
			if len(v.Candidates) > 0 || (v.Warning != tc.reason && (len(v.Skipped) != 1 || v.Skipped[0].Reason != tc.reason)) {
				t.Fatalf("unsafe preview %+v", v)
			}
			f.request("/move", tierMovie, 409)
			if f.puts != 0 {
				t.Fatal("unsafe request")
			}
		})
	}
}

func TestTierVerificationAndRestart(t *testing.T) {
	f := makeTier(t)
	f.request("/run", "{}", 202)
	s := f.svc
	if !s.tick.TryLock() {
		t.Fatal("tick held during copy")
	}
	s.tick.Unlock()
	if _, err := s.Store.Acquire("radarr:1", "archive"); err == nil {
		t.Fatal("archive entered leased title")
	}
	if _, _, err := s.beginSeed(SeedPlan{Titles: []string{"sonarr:2"}}, false); err == nil {
		t.Fatal("seeding overlapped tiering")
	}
	f.restart()
	if st := f.tick(time.Minute); st.Job == nil || st.Job.Phase != "checking" {
		t.Fatal("path alone verified")
	}
	f.write("/slow/movies/Movie/video.mkv", "da")
	if st := f.tick(2 * time.Minute); st.Job.CopiedBytes != 2 {
		t.Fatal("missing progress")
	}
	f.write("/slow/movies/Movie/video.mkv", "data")
	f.write("/slow/movies/Movie/en.srt", "hi")
	if st := f.tick(3 * time.Minute); st.Job == nil {
		t.Fatal("source still occupied")
	}
	f.request("/stop", "{}", 200)
	if err := os.RemoveAll(f.root + "/fast/movies/Movie"); err != nil {
		t.Fatal(err)
	}
	st := f.tick(4 * time.Minute)
	if f.puts != 1 || st.Job != nil || st.Run != nil || len(st.Results) != 1 || st.Results[0].Result != "done" || len(s.Store.Snapshot().Leases) != 0 {
		t.Fatalf("wrong outcome %+v", st)
	}
}

func TestTierHaltAndDismiss(t *testing.T) {
	for _, mode := range []string{"restart", "stall", "write failure"} {
		t.Run(mode, func(t *testing.T) {
			f := makeTier(t)
			f.oldPath = mode == "restart"
			f.fail = mode == "write failure"
			f.request("/settings", tierSettings, 200)
			f.request("/move", tierMovie, 202)
			if f.oldPath {
				f.restart()
			}
			if mode == "stall" {
				f.commands = `[{"id":5,"name":"BulkMoveMovie","status":"started","body":{"movies":[{"movieId":1}]}}]`
				if st := f.tick(31 * time.Minute); st.Job.Phase == "halted" {
					t.Fatal("active command ignored")
				}
				f.commands = "[]"
			}
			st := f.tick(33 * time.Minute)
			if st.Job == nil || st.Job.Phase != "halted" || st.Run != nil || st.Results[0].Result != "failed" {
				t.Fatalf("missing halt %+v", st)
			}
			f.restart()
			f.tick(time.Hour)
			f.request("/run", "{}", 409)
			if f.svc.Store.Snapshot().Leases["radarr:1"].Owner != "tiering" || f.puts != 1 {
				t.Fatal("lost lease or replayed request")
			}
			f.request("/dismiss", "{}", 200)
			if f.puts != 1 || len(f.svc.Store.Snapshot().Leases) > 0 {
				t.Fatal("dismissal changed media or retained lease")
			}
		})
	}
}

func TestTierScheduleAndSpace(t *testing.T) {
	f := makeTier(t)
	cfg := tieringapi.DefaultSettings()
	cfg.Enabled = true
	cfg.Start, cfg.End = "23:00", "02:00"
	for _, tc := range []struct {
		hour int
		want bool
	}{{22, false}, {23, true}, {0, true}, {1, true}, {2, false}} {
		if f.svc.tierWindow(cfg, time.Date(2026, 1, 1, tc.hour, 0, 0, 0, time.UTC)) != tc.want {
			t.Errorf("hour %d", tc.hour)
		}
	}
	f.series = true
	f.request("/settings", tierSettings, 200)
	f.fast = 200 * archivetier.GB
	f.tick(0)
	if f.puts != 0 {
		t.Fatal("started at threshold")
	}
	f.fast--
	f.tick(time.Minute)
	if f.puts != 1 {
		t.Fatal("did not start below threshold")
	}
	if err := os.Rename(f.root+"/fast/movies/Movie", f.root+"/slow/movies/Movie"); err != nil {
		t.Fatal(err)
	}
	f.fast = 250 * archivetier.GB
	f.tick(2 * time.Minute)
	if f.puts != 2 {
		t.Fatal("run stopped before target")
	}
	if err := os.Rename(f.root+"/fast/series/Show", f.root+"/slow/series/Show"); err != nil {
		t.Fatal(err)
	}
	f.fast = 300 * archivetier.GB
	if st := f.tick(3 * time.Minute); st.Run != nil || st.Job != nil || len(st.Results) != 2 {
		t.Fatalf("run did not finish %+v", st)
	}
	f.request("/run", "{}", 409)
}

func TestTierManualSafety(t *testing.T) {
	f := makeTier(t)
	f.fast = 301 * archivetier.GB
	f.history = fmt.Sprintf(`{"recordsFiltered":1,"data":[{"id":9,"media_type":"movie","rating_key":101,"date":%d}]}`, f.now.Unix())
	f.request("/run", "{}", 409)
	f.slow = 500*archivetier.GB + 5
	f.request("/move", tierMovie, 409)
	f.slow++
	if err := f.svc.Store.SaveSeeding(&SeedJob{Phase: "moving"}); err != nil {
		t.Fatal(err)
	}
	f.request("/move", tierMovie, 409)
	if err := f.svc.Store.SaveSeeding(&SeedJob{Phase: "complete"}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Store.UpdateSeeding(func(st *State) error { st.ArchivePaused = true; return nil }); err != nil {
		t.Fatal(err)
	}
	f.request("/move", tierMovie, 409)
	if err := f.svc.Store.UpdateSeeding(func(st *State) error { st.ArchivePaused = false; return nil }); err != nil {
		t.Fatal(err)
	}
	f.request("/move", tierMovie, 202)
	if f.puts != 1 {
		t.Fatal("manual single did not bypass age and target")
	}
}

func TestTierHTTPAndPersistence(t *testing.T) {
	f := makeTier(t)
	f.svc.Config.Tiering.Enabled = false
	if f.request("", "", 200).Configured {
		t.Fatal("disabled policy available")
	}
	f.request("/run", "{}", 503)
	f.svc.Config.Tiering.Enabled = true
	f.svc.DryRun = true
	if !f.request("", "", 200).DryRun {
		t.Fatal("missing dry-run status")
	}
	f.waitPreview()
	f.request("/settings", tierSettings, 409)
	f.svc.DryRun = false
	if call(t, f.svc, "GET", "/tiering", "", "").Code != 401 {
		t.Fatal("missing authentication")
	}
	for _, bad := range []string{"null", "", `{"enabled":true}`, tierSettings + "{}", strings.Replace(tierSettings, "200", "300", 1), strings.Replace(tierSettings, "14", "0", 1), strings.Replace(tierSettings, "00:00", "1:00", 1), strings.Replace(tierSettings, "true", "null", 1), strings.Replace(tierSettings, "true", `false,"enabled":true`, 1)} {
		f.request("/settings", bad, 400)
	}
	f.request("/keep", tierMovie, 400)
	f.request("/move", `{"kind":"sonarr","id":1,"apply":true}`, 400)
	f.request("/run", `{"id":1}`, 400)
	f.request("/settings", tierSettings, 200)
	f.request("/keep", `{"kind":"radarr","id":1,"keep":true,"requestedBy":"Operator"}`, 200)
	f.restart()
	v := f.preview()
	if !v.Settings.Enabled || v.Settings.Start != "00:00" || len(v.Kept) != 1 || len(v.Candidates) != 0 {
		t.Fatalf("settings lost %+v", v)
	}
	f.request("/move", tierMovie, 409)
	b, err := os.ReadFile(filepath.Join(f.svc.Store.dir, "audit.jsonl"))
	if err != nil || strings.Count(string(b), `"actor":"Operator"`) != 2 || !strings.Contains(string(b), `"before":`) || !strings.Contains(string(b), `"after":`) {
		t.Fatal("missing audit evidence")
	}
	f.request("/keep", `{"kind":"radarr","id":1,"keep":false}`, 200)
	f.request("/move", tierMovie, 202)
}

func TestTierSeedQueueResumesAfterRestart(t *testing.T) {
	f := seedFake(t)
	p := f.plan()
	f.queueState(SeedQueueEntry{Hash: p.Hash, PlanHash: p.PlanHash, Name: p.Name})
	if err := f.svc.Store.updatePolicy("tiering", func(st *State) error {
		st.Tiering.Job = &tierJob{tierProgress: tierProgress{tierEntry: tierEntry{Kind: "sonarr", ID: 33}, Phase: "moving"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.svc.Seeding.Context = ctx
	if !f.svc.ResumeSeedQueue() {
		t.Fatal("did not resume queue")
	}
	if !f.svc.seedQueueStep(ctx) {
		t.Fatal("queue admitted a job during copy")
	}
	if err := f.svc.Store.updatePolicy("tiering", func(st *State) error { st.Tiering.Job = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	f.svc.WaitSeeding()
	if st := f.svc.Store.Snapshot(); len(st.SeedQueue) != 0 || st.Seeding == nil || st.Seeding.Phase != "complete" {
		t.Fatal("queue stranded after copy")
	}
}

func TestTierAuditFailurePreventsWrite(t *testing.T) {
	f := makeTier(t)
	if err := os.Mkdir(filepath.Join(f.svc.Store.dir, "audit.jsonl"), 0700); err != nil {
		t.Fatal(err)
	}
	f.request("/move", tierMovie, 409)
	if f.puts != 0 || f.svc.Store.Snapshot().Tiering.Job != nil || f.svc.Store.WriteAllowed() == nil {
		t.Fatal("failed audit allowed intent")
	}
}

func TestTierWindowClosesDuringCopy(t *testing.T) {
	f := makeTier(t)
	f.series = true
	f.now = time.Date(2026, 1, 1, 5, 50, 0, 0, time.UTC)
	f.request("/settings", strings.Replace(strings.Replace(tierSettings, "00:00", "01:00", 1), "00:00", "06:00", 1), 200)
	f.tick(0)
	if f.puts != 1 {
		t.Fatal("expected first move")
	}
	if err := os.Rename(f.root+"/fast/movies/Movie", f.root+"/slow/movies/Movie"); err != nil {
		t.Fatal(err)
	}
	st := f.tick(11 * time.Minute)
	if st.Run != nil || st.Job != nil || len(st.Results) != 1 || f.puts != 1 {
		t.Fatal("continued after window")
	}
}

func TestTierReadFailuresUseLastProgress(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
	}{
		{"path", "Check library path"},
		{"commands", "Commands unavailable"},
		{"mount", "Check disk mounts"},
		{"destination", "Check destination"},
		{"source", "Check source"},
	} {
		for _, recover := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recover=%t", tc.name, recover), func(t *testing.T) {
				f := makeTier(t)
				f.request("/move", tierMovie, 202)
				f.write("/slow/movies/Movie/video.mkv", "d")
				progress := f.tick(20 * time.Minute).Job
				var symlink string
				switch tc.name {
				case "path":
					f.before = func(r *http.Request) (int, string) {
						if r.URL.Path == "/api/v3/movie/1" {
							return 503, ""
						}
						return 0, ""
					}
				case "commands":
					f.commands = "null"
				case "mount":
					f.mountsDown = true
				case "destination":
					symlink = "/slow/movies/Movie/blocked"
				case "source":
					f.write("/slow/movies/Movie/video.mkv", "data")
					f.write("/slow/movies/Movie/en.srt", "hi")
					symlink = "/fast/movies/Movie/blocked"
				}
				if symlink != "" {
					if err := os.Symlink("missing", f.root+symlink); err != nil {
						t.Fatal(err)
					}
				}
				for _, d := range []time.Duration{21 * time.Minute, 49 * time.Minute} {
					got := f.tick(d).Job
					if got == nil || got.Phase != progress.Phase || got.CopiedBytes != progress.CopiedBytes || !got.ProgressAt.Equal(progress.ProgressAt) {
						t.Fatalf("failed check changed progress: %+v", got)
					}
				}
				if recover {
					f.before, f.commands, f.mountsDown = nil, "[]", false
					if symlink != "" {
						if err := os.Remove(f.root + symlink); err != nil {
							t.Fatal(err)
						}
					}
					f.completeMovie()
				}
				got := f.tick(51 * time.Minute)
				if len(got.Results) != 1 || got.Results[0].At.Before(f.now.Add(51*time.Minute)) || f.puts != 1 {
					t.Fatalf("missing final result: %+v", got)
				}
				if recover {
					if got.Job != nil || got.Results[0].Result != "done" {
						t.Fatalf("did not recover: %+v", got)
					}
				} else if got.Job == nil || got.Job.Phase != "halted" || got.Job.Error != tc.reason {
					t.Fatalf("wrong stall reason: %+v", got.Job)
				}
			})
		}
	}
}

func TestTierDefiniteFailuresHaltImmediately(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		setup        func(*tierFixture)
	}{
		{"failed command", "Move failed", func(f *tierFixture) {
			f.commands = `[{"id":7,"name":"MoveMovie","status":"failed","body":{"movieId":1}}]`
		}},
		{"wrong destination", "Check destination", func(f *tierFixture) {
			f.commands = `[{"id":7,"name":"MoveMovie","status":"started","body":{"movieId":1,"destinationRootFolder":"/wrong"}}]`
		}},
		{"wrong path", "Check library path", func(f *tierFixture) {
			f.before = func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v3/movie/1" {
					return 200, `{"id":1,"path":"/wrong/Movie"}`
				}
				return 0, ""
			}
		}},
		{"oversized file", "File size changed", func(f *tierFixture) {
			f.write("/slow/movies/Movie/video.mkv", "extra")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := makeTier(t)
			f.request("/move", tierMovie, 202)
			tc.setup(f)
			st := f.tick(time.Minute)
			if st.Job == nil || st.Job.Phase != "halted" || st.Job.Error != tc.reason || f.puts != 1 {
				t.Fatalf("wrong failure: %+v", st.Job)
			}
		})
	}
}

func (f *tierFixture) completeMovie() {
	f.t.Helper()
	f.write("/slow/movies/Movie/video.mkv", "data")
	f.write("/slow/movies/Movie/en.srt", "hi")
	if err := os.RemoveAll(f.root + "/fast/movies/Movie"); err != nil {
		f.t.Fatal(err)
	}
}

func TestTierCompletionWaitsForMoveCommand(t *testing.T) {
	f := makeTier(t)
	f.commands = `[{"id":7,"name":"MoveMovie","status":"completed","body":{"movieId":1}}]`
	f.request("/move", tierMovie, 202)
	f.completeMovie()
	f.commands = strings.Replace(f.commands, "completed", "started", 1)
	st := f.tick(time.Minute)
	if st.Job == nil || st.Job.CopiedBytes != 6 || len(st.Results) != 0 {
		t.Fatalf("completed while command active: %+v", st)
	}
	f.commands = strings.Replace(f.commands, "movieId\":1", "movieId\":9", 1)
	if st := f.tick(2 * time.Minute); st.Job != nil || st.Results[0].Result != "done" {
		t.Fatalf("unrelated move blocked completion: %+v", st)
	}
}

func TestTierEditorSurvivesClientCancellation(t *testing.T) {
	f := makeTier(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.before = func(r *http.Request) (int, string) {
		if r.Method == "PUT" {
			cancel()
			deadline, ok := r.Context().Deadline()
			if r.Context().Err() != nil || !ok || time.Until(deadline) > 60*time.Second || time.Until(deadline) < 59*time.Second {
				t.Error("editor did not have an independent 60-second deadline")
			}
		}
		return 0, ""
	}
	w := f.serve(ctx, "POST", "/move", tierMovie)
	if w.Code != 202 || f.puts != 1 || f.svc.Store.Snapshot().Tiering.Job == nil {
		t.Fatalf("editor attempt lost: %d %s", w.Code, w.Body)
	}
}

func TestTierDismissChecksCommands(t *testing.T) {
	f := makeTier(t)
	f.fail = true
	f.request("/move", tierMovie, 202)
	for _, tc := range []struct {
		commands, error string
	}{
		{`[{"id":7,"name":"MoveMovie","status":"queued","body":{"movieId":1}}]`, "Still moving"},
		{"null", "Commands unavailable"},
	} {
		f.commands = tc.commands
		w := f.serve(context.Background(), "POST", "/dismiss", "{}")
		if w.Code != 409 || !strings.Contains(w.Body.String(), tc.error) || f.svc.Store.Snapshot().Tiering.Job == nil {
			t.Fatalf("bad dismiss response: %d %s", w.Code, w.Body)
		}
	}
	f.commands = `[{"id":7,"name":"MoveMovie","status":"queued","body":{"movieId":9}}]`
	f.request("/dismiss", "{}", 200)
}

func TestTierBulkTriesAnotherTitleOnlyBeforeIntent(t *testing.T) {
	for _, tc := range []struct {
		name         string
		onRecheck    func(*tierFixture)
		overrideCode int
		want         int
	}{
		{"now playing", func(f *tierFixture) {
			f.activity = `{"stream_count":1,"sessions":[{"rating_key":"101","media_type":"movie"}]}`
		}, 0, 2},
		{"files changed", func(f *tierFixture) { f.write("/fast/movies/Movie/video.mkv", "extra") }, 0, 2},
		{"destination appeared", func(f *tierFixture) { f.write("/slow/movies/Movie/conflict", "x") }, 0, 2},
		{"first doesn't fit", func(f *tierFixture) { f.slow = 500*archivetier.GB + 4 }, 0, 2},
		{"Arr unavailable", func(*tierFixture) {}, 503, 0},
		{"disk unavailable", func(f *tierFixture) { f.mountsDown = true }, 0, 0},
		{"editor failed after intent", func(f *tierFixture) { f.fail = true }, 0, 1},
	} {
		for _, manual := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/manual=%t", tc.name, manual), func(t *testing.T) {
				f := makeTier(t)
				f.series = true
				f.request("/settings", tierSettings, 200)
				f.before = func(r *http.Request) (int, string) {
					if r.URL.Path == "/api/v3/movie/1" {
						tc.onRecheck(f)
						return tc.overrideCode, ""
					}
					return 0, ""
				}
				if manual {
					want := 202
					if tc.want == 0 {
						want = 409
					}
					f.request("/run", "{}", want)
				} else {
					f.tick(0)
				}
				job := f.svc.Store.Snapshot().Tiering.Job
				if tc.want == 0 && (job != nil || f.puts != 0) || tc.want != 0 && (job == nil || job.ID != tc.want || f.puts != 1) {
					t.Fatalf("wrong editor attempt: puts=%d job=%+v", f.puts, job)
				}
			})
		}
	}
}

func TestTierOwnerControlsInterlockWithIntent(t *testing.T) {
	for _, control := range []string{"keep", "stop", "disable"} {
		t.Run(control, func(t *testing.T) {
			f := makeTier(t)
			f.request("/settings", tierSettings, 200)
			if control == "stop" {
				err := f.svc.Store.updatePolicy("tiering", func(st *State) error {
					st.Tiering.Run = &tierRun{Active: true}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			called := false
			f.before = func(r *http.Request) (int, string) {
				if r.URL.Path != "/api/v3/movie/1" {
					return 0, ""
				}
				called = true
				switch control {
				case "keep":
					f.request("/keep", `{"kind":"radarr","id":1,"keep":true}`, 200)
				case "stop":
					f.request("/stop", "{}", 200)
				case "disable":
					f.request("/settings", strings.Replace(tierSettings, "true", "false", 1), 200)
				}
				return 0, ""
			}
			st := f.tick(0)
			if !called || st.Job != nil || st.Run != nil || f.puts != 0 {
				t.Fatalf("owner control lost to admission: %+v", st)
			}
			audit, err := os.ReadFile(filepath.Join(f.svc.Store.dir, "audit.jsonl"))
			if err != nil || bytes.Contains(audit, []byte(`"tiering_intent"`)) {
				t.Fatal("refusal recorded an intent")
			}
		})
	}
}

func TestTierActionWaitsForWorkLock(t *testing.T) {
	for _, action := range []string{"/move", "/run", "/dismiss"} {
		for _, timeout := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/timeout=%t", action, timeout), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := makeTier(t)
					f.now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
					if action == "/dismiss" {
						f.fail = true
						f.request("/move", tierMovie, 202)
					}
					body, want := "{}", 202
					if action == "/move" {
						body = tierMovie
					} else if action == "/dismiss" {
						want = 200
					} else {
						f.history = `{"recordsFiltered":0,"data":[]}`
						// Fake time starts before the imported titles in this fixture.
						want = 409
					}
					lock := &f.svc.tier.work
					lock.Lock()
					expected := time.Second
					if timeout {
						defer lock.Unlock()
						want, expected = 409, 5*time.Second
					} else {
						time.AfterFunc(time.Second, lock.Unlock)
					}
					start := time.Now()
					w := f.serve(context.Background(), "POST", action, body)
					if w.Code != want || time.Since(start) < expected || timeout != strings.Contains(w.Body.String(), "Busy") {
						t.Fatalf("unexpected result after %s: %d %s", time.Since(start), w.Code, w.Body)
					}
				})
			})
		}
	}
}

func TestTierPreviewRefreshServesCachedRowsAndLiveState(t *testing.T) {
	f := makeTier(t)
	f.series = true
	blockHistory := func() (chan struct{}, chan struct{}) {
		entered, release := make(chan struct{}, 1), make(chan struct{})
		f.before = func(r *http.Request) (int, string) {
			if r.URL.Query().Get("cmd") == "get_history" {
				select {
				case entered <- struct{}{}:
				default:
					t.Error("overlapping refresh")
				}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
			return 0, ""
		}
		return entered, release
	}
	entered, release := blockHistory()
	if v := f.request("", "", 200); !v.Loading || v.Warning != "" || v.Candidates == nil || v.Skipped == nil || len(v.Candidates)+len(v.Skipped) != 0 {
		t.Fatalf("wrong cold response: %+v", v)
	}
	<-entered
	if v := f.request("", "", 200); !v.Loading || v.Warning != "" {
		t.Fatalf("refresh state lost: %+v", v)
	}
	close(release)
	f.waitPreview()
	f.before = nil
	if v := f.request("", "", 200); v.Loading || len(v.Candidates) != 2 || f.historyReads != 1 {
		t.Fatalf("wrong cached response: %+v", v)
	}
	entered, release = blockHistory()
	cached, loading := f.svc.previewTier(f.now.Add(31*time.Second), true)
	if !loading || cached == nil || len(cached.rows) != 2 {
		t.Fatal("aged cache was discarded")
	}
	<-entered
	close(release)
	f.waitPreview()
	f.before = nil
	f.request("/move", tierMovie, 202)
	entered, release = blockHistory()
	if v := f.request("", "", 200); !v.Loading || v.Job == nil || len(v.Candidates) != 1 || len(v.Skipped) != 1 {
		t.Fatalf("invalidated cache was discarded: %+v", v)
	}
	<-entered
	f.fast = 195 * archivetier.GB
	f.completeMovie()
	f.tick(time.Minute)
	if v := f.request("", "", 200); !v.Loading || v.Job != nil || v.Fast.FreeBytes != f.fast || len(v.Candidates) != 1 || len(v.Skipped) != 0 || len(v.Results) != 1 {
		t.Fatalf("preview did not use live state: %+v", v)
	}
	close(release)
	f.waitPreview()
	if cached, _ := f.svc.previewTier(f.now, false); len(cached.rows) != 1 || cached.rows[0].ID != 2 {
		t.Fatal("stale refresh restored the completed title")
	}
	entered, _ = blockHistory()
	f.request("", "", 200)
	<-entered
	f.svc.stopTierRefresh()
	if v := f.request("", "", 200); v.Loading || len(v.Candidates) != 1 || len(v.Skipped) != 0 {
		t.Fatalf("cancelled refresh altered cached rows: %+v", v)
	}
}

func TestTierSummaryReadsOnlyLiveJobAndRun(t *testing.T) {
	f := makeTier(t)
	f.request("/move", tierMovie, 202)
	f.before = func(*http.Request) (int, string) {
		t.Error("summary did an upstream read")
		return 503, ""
	}
	f.svc.tier.volume = func(string) (archivetier.Volume, error) {
		t.Error("summary read a filesystem")
		return archivetier.Volume{}, errors.New("unexpected filesystem read")
	}
	for _, configured := range []bool{true, false} {
		f.svc.Config.Tiering.Enabled = configured
		w := f.serve(context.Background(), "GET", "?summary=1", "")
		var fields map[string]json.RawMessage
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &fields) != nil || len(fields) != 3 ||
			string(fields["configured"]) != fmt.Sprint(configured) ||
			(string(fields["job"]) != "null") != configured || (string(fields["run"]) != "null") != configured ||
			fields["job"] == nil || fields["run"] == nil {
			t.Fatalf("wrong summary: %d %s", w.Code, w.Body)
		}
	}
}

func TestTierFastChecksLeaveArchiveCycleAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := makeTier(t)
		f.request("/move", tierMovie, 202)
		f.write("/slow/movies/Movie/video.mkv", "d")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.svc.RunTierChecks(ctx, func(err error) { t.Error(err) })
		}()
		defer func() { cancel(); <-done }()
		f.svc.tick.Lock()
		defer f.svc.tick.Unlock()
		time.Sleep(9 * time.Second) // Advances the synctest clock.
		if f.svc.Store.Snapshot().Tiering.Job.CopiedBytes != 0 {
			t.Fatal("checked before the first tick")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		st := f.svc.Store.Snapshot()
		if st.Tiering.Job.CopiedBytes != 1 || !st.Checked.IsZero() || f.puts != 1 {
			t.Fatalf("fast check altered archive cadence or replayed a write: %+v", st)
		}
	})
}

func TestTierProgressCheckpoint(t *testing.T) {
	f := makeTier(t)
	f.request("/move", tierMovie, 202)
	f.tick(time.Second)
	path := filepath.Join(f.svc.Store.dir, "state.json")
	stat := func() os.FileInfo {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	before := stat()
	f.tick(5 * time.Second)
	if !os.SameFile(before, stat()) {
		t.Fatal("unchanged check rewrote state")
	}
	f.write("/slow/movies/Movie/video.mkv", "d")
	f.tick(10 * time.Second)
	f.write("/slow/movies/Movie/video.mkv", "da")
	f.tick(20 * time.Second)
	if got := f.request("?summary=1", "", 200).Job.CopiedBytes; got != 2 || !os.SameFile(before, stat()) {
		t.Fatalf("progress was hidden or written too early: %d", got)
	}
	f.tick(32 * time.Second)
	b, err := os.ReadFile(path)
	var state State
	if err != nil || json.Unmarshal(b, &state) != nil || state.Tiering.Job.CopiedBytes != 2 {
		t.Fatal("progress was not checkpointed")
	}
	before = stat()
	f.tick(time.Minute)
	if !os.SameFile(before, stat()) {
		t.Fatal("unchanged checkpoint rewrote state")
	}
}

func TestTierPartialFilesOnlyCountForProgress(t *testing.T) {
	f := makeTier(t)
	f.request("/move", tierMovie, 202)
	f.write("/slow/movies/Movie/video.mkv.partial~", "data")
	f.write("/slow/movies/Movie/en.srt.partial~", "hi")
	if err := os.RemoveAll(f.root + "/fast/movies/Movie"); err != nil {
		t.Fatal(err)
	}
	got := f.tick(time.Minute)
	if got.Job == nil || got.Job.CopiedBytes != 6 || len(got.Results) != 0 {
		t.Fatalf("wrong progress for partial files: %+v", got)
	}
	for _, name := range []string{"video.mkv", "en.srt"} {
		path := filepath.Join(f.root, "slow/movies/Movie", name)
		if err := os.Rename(path+".partial~", path); err != nil {
			t.Fatal(err)
		}
	}
	if got = f.tick(2 * time.Minute); got.Job != nil || len(got.Results) != 1 || got.Results[0].Result != "done" {
		t.Fatalf("final filenames did not verify: %+v", got)
	}
}

func TestTierConfig(t *testing.T) {
	f := makeTier(t)
	c := f.svc.Config
	c.Tiering.Roots["radarr"] = TierRoots{From: "/fast", To: "/slow/movies"}
	if c.Validate() == nil {
		t.Fatal("accepted overlapping roots")
	}
	c.Tiering.Enabled = false
	if err := c.Validate(); err != nil {
		t.Fatal("validated disabled block")
	}
}
