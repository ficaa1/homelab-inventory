package mediapolicy

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/archivetier"
	"github.com/ficaa1/homelab-inventory/internal/mediapolicy/tieringapi"
)

type tierFact struct {
	tierTitle
	source, destination, plexKey string
	item                         archivetier.LibraryItem
	played, added                time.Time
	reason                       string
	files                        map[string]int64
	baseline                     []int
}

type tierScan struct {
	at           time.Time
	version      uint64
	fast, slow   tierDisk
	sourceDevice uint64
	rows         []tierFact
	warning      string
}

func (s *Service) tierDisks() (tierScan, error) {
	c := s.Config.Tiering
	scan := tierScan{fast: tierDisk{Name: c.FastName}, slow: tierDisk{Name: c.SlowName}}
	volume := s.tier.volume
	if volume == nil {
		volume = (archivetier.LocalFilesystem{}).Volume
	}
	var devices [2]uint64
	for i, kind := range tierKinds {
		roots := c.Roots[kind]
		for side, root := range []string{roots.From, roots.To} {
			local, err := seedMap(root, c.Mounts)
			if err != nil {
				return scan, errors.New("Check disk mounts")
			}
			v, err := volume(local)
			if err != nil || !v.ReadOnly || v.Free < 0 || v.Total <= 0 || v.Free > v.Total {
				return scan, errors.New("Check disk mounts")
			}
			if i == 0 {
				devices[side] = v.Device
				disk := []*tierDisk{&scan.fast, &scan.slow}[side]
				disk.FreeBytes, disk.TotalBytes = v.Free, v.Total
			} else if v.Device != devices[side] {
				return scan, errors.New("Check disk mounts")
			}
		}
	}
	if devices[0] == devices[1] {
		return scan, errors.New("Check disk mounts")
	}
	scan.sourceDevice = devices[0]
	return scan, nil
}

// previewTier serves the last scan even while a replacement is running.
func (s *Service) previewTier(now time.Time, refresh bool) (*tierScan, bool) {
	w := &s.tier
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	cached := w.cache
	if w.closed {
		return cached, w.refreshDone != nil
	}
	if w.refreshDone != nil || !w.read.TryLock() {
		return cached, true
	}
	if !refresh || cached != nil && cached.version == w.version && !now.Before(cached.at) && now.Sub(cached.at) < 30*time.Second {
		w.read.Unlock()
		return cached, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	w.refreshDone, w.refreshCancel = make(chan struct{}), cancel
	go func() {
		s.readTier(ctx, now)
		cancel()
		w.cacheMu.Lock()
		defer w.cacheMu.Unlock()
		w.read.Unlock()
		close(w.refreshDone)
		w.refreshDone, w.refreshCancel = nil, nil
	}()
	return cached, true
}

func (s *Service) stopTierRefresh() {
	w := &s.tier
	w.cacheMu.Lock()
	w.closed = true
	done := w.refreshDone
	if done != nil {
		w.refreshCancel()
	}
	w.cacheMu.Unlock()
	if done != nil {
		<-done
	}
}

// readTier is called with read held. Admissions always perform a fresh scan.
func (s *Service) readTier(ctx context.Context, now time.Time) *tierScan {
	w := &s.tier
	w.cacheMu.Lock()
	version := w.version
	w.cacheMu.Unlock()
	started := time.Now()
	scan, err := s.tierDisks()
	scan.at, scan.version = now, version
	if err != nil {
		scan.warning = err.Error()
	} else {
		scan.warning = s.scanTier(ctx, &scan)
	}
	scan.at = now.Add(time.Since(started))
	w.cacheMu.Lock()
	if ctx.Err() == nil && version == w.version {
		w.cache = &scan
	}
	w.cacheMu.Unlock()
	return &scan
}

func (s *Service) invalidateTier(remove string) {
	w := &s.tier
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	w.version++
	if remove != "" && w.cache != nil {
		cache := *w.cache
		cache.rows = slices.DeleteFunc(slices.Clone(cache.rows), func(f tierFact) bool { return f.key() == remove })
		w.cache = &cache
	}
}

func (s *Service) scanTier(ctx context.Context, scan *tierScan) string {
	c := s.Config.Tiering
	var items []archivetier.LibraryItem
	var targets []archivetier.Target
	for _, kind := range tierKinds {
		client := s.LibraryClients[kind]
		if client == nil || client.Preflight(ctx) != nil {
			return "Check library apps"
		}
		library, err := client.Library(ctx)
		if err != nil {
			return "Library unavailable"
		}
		root := c.Roots[kind].From
		for _, item := range library {
			item.Path = strings.TrimRight(item.Path, "/")
			if item.SizeBytes <= 0 || item.Path == root || !seedUnder(item.Path, root) {
				continue
			}
			items = append(items, item)
			if s.Config.Archive.PlexKeys[item.Identity.Key()] == "" {
				targets = append(targets, item.Identity)
			}
		}
	}
	if len(items) == 0 {
		return ""
	}
	if s.TierPlex == nil {
		return "Play history unknown"
	}
	// Share the archive's complete external-ID index when available, never
	// unresolved identities from a previous lookup.
	if s.tier.plex.PlexLibraries == nil {
		s.tier.plex.PlexLibraries = s.Store.Snapshot().Archive.PlexLibraries
	}
	if s.TierPlex.ResolveTargets(ctx, targets, &s.tier.plex, scan.at) != nil {
		return "Play history unknown"
	}
	// Do not hand Arr a folder that would move another title with it.
	owners := map[string]int{}
	for _, item := range items {
		owners[item.Path]++
	}
	shared := map[string]bool{}
	for _, item := range items {
		for parent := filepath.Dir(item.Path); parent != "/"; parent = filepath.Dir(parent) {
			if owners[parent] > 0 {
				shared[parent], shared[item.Path] = true, true
			}
		}
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return "Check interrupted"
		}
		key := s.Config.Archive.PlexKeys[item.Identity.Key()]
		if key == "" {
			key = s.tier.plex.PlexIdentities[item.Identity.Key()].Key
		}
		fact := tierFact{tierTitle: tierTitle{tierEntry{item.Kind, item.ID, item.Title, item.SizeBytes}, item.Year}, source: item.Path, item: item, plexKey: key}
		fact.destination = filepath.Join(c.Roots[item.Kind].To, filepath.Base(item.Path))
		if owners[item.Path] > 1 || shared[item.Path] {
			fact.reason = "Shared folder"
		} else if id, err := strconv.Atoi(key); err != nil || id <= 0 || strconv.Itoa(id) != key {
			fact.reason = "Play history unknown"
		} else {
			var err error
			fact.reason, err = s.inspectTier(ctx, &fact, scan.sourceDevice)
			if err != nil {
				return err.Error()
			}
		}
		scan.rows = append(scan.rows, fact)
	}
	plays, err := s.TierPlex.LastPlayed(ctx)
	if err != nil {
		return "Play history unknown"
	}
	for i := range scan.rows {
		f := &scan.rows[i]
		f.played = plays[f.plexKey]
	}
	playing, err := s.TierPlex.PlayingTitles(ctx)
	if err != nil {
		return "Playback unknown"
	}
	for _, kind := range tierKinds {
		client := s.LibraryClients[kind]
		queue, err := client.Queue(ctx)
		if err != nil {
			return "Queue unavailable"
		}
		cmds, err := client.SeedCommands(ctx)
		if err != nil {
			return "Commands unavailable"
		}
		for i := range scan.rows {
			f := &scan.rows[i]
			if f.Kind != kind || f.reason != "" {
				continue
			}
			f.reason = f.activity(queue, cmds, playing)
		}
	}
	return ""
}

func (f *tierFact) activity(queue []archivetier.QueueItem, cmds []archivetier.SeedCommand, playing map[string]bool) string {
	if playing[f.plexKey] {
		return "Playing"
	}
	if slices.ContainsFunc(queue, func(q archivetier.QueueItem) bool { return q.Matches(f.item.Identity) }) {
		return "Downloading"
	}
	f.baseline = nil
	for _, cmd := range cmds {
		if touches, known := commandScope(cmd, f.tierEntry); known && !touches {
			continue
		}
		if commandBusy(cmd) {
			return "Busy"
		}
		if moveCommand(cmd) {
			f.baseline = append(f.baseline, cmd.ID)
		}
	}
	return ""
}

func commandBusy(cmd archivetier.SeedCommand) bool {
	switch cmd.Status {
	case "completed", "failed", "aborted", "cancelled":
		return false
	}
	return true
}

func moveCommand(cmd archivetier.SeedCommand) bool {
	switch strings.ToLower(cmd.Name) {
	case "bulkmovemovie", "bulkmoveseries", "movemovie", "moveseries":
		return true
	}
	return false
}

// A command with no usable scope may touch every title. It blocks admission
// but cannot establish that a specific persisted move is still running.
func commandScope(cmd archivetier.SeedCommand, t tierEntry) (touches, known bool) {
	b := cmd.Body
	id, ids := b.MovieID, b.MovieIDs
	var entries []int
	if t.Kind == "sonarr" {
		id, ids = b.SeriesID, b.SeriesIDs
		for _, m := range b.Series {
			entries = append(entries, m.ID)
		}
	} else {
		for _, m := range b.Movies {
			entries = append(entries, m.ID)
		}
	}
	if id < 0 {
		return false, false
	}
	for _, v := range append(entries, ids...) {
		if v <= 0 {
			return false, false
		}
		if v == t.ID {
			touches = true
		}
	}
	return touches || id == t.ID, id > 0 || len(ids)+len(entries) > 0
}

func (s *Service) inspectTier(ctx context.Context, f *tierFact, device uint64) (string, error) {
	mounts := s.Config.Tiering.Mounts
	local, err := seedMap(f.source, mounts)
	if err != nil {
		return "Files unknown", nil
	}
	dst, err := seedMap(f.destination, mounts)
	if err != nil {
		return "Destination unknown", nil
	}
	if _, err := os.Lstat(dst); err == nil {
		return "Already on " + s.Config.Tiering.SlowName, nil
	} else if !os.IsNotExist(err) {
		return "Destination unknown", nil
	}
	files, added, err := s.LibraryClients[f.Kind].LibraryFiles(ctx, f.item)
	if err != nil {
		if errors.Is(err, archivetier.ErrLibraryFilesUnavailable) {
			return "", errors.New("Library unavailable")
		}
		return "Files unknown", nil
	}
	f.added = added
	manifest, err := (archivetier.LocalFilesystem{}).WalkContext(ctx, local)
	if err != nil || len(manifest) == 0 {
		return "Files unknown", nil
	}
	f.files = map[string]int64{}
	var total int64
	for _, file := range manifest {
		rel, err := filepath.Rel(local, file.Path)
		if err != nil || !seedRelative(rel) || file.Device != device || file.Size < 0 || total > math.MaxInt64-file.Size {
			return "Files unknown", nil
		}
		links, err := seedLinks(file.Path)
		if err != nil || links == 0 {
			return "Links unknown", nil
		}
		if links > 1 {
			return "Seeding", nil
		}
		f.files[rel] = file.Size
		total += file.Size
	}
	for _, file := range files {
		if !seedUnder(file.Path, f.source) || f.files[strings.TrimPrefix(file.Path, f.source+"/")] != file.Size {
			return "Files changed", nil
		}
	}
	f.SizeBytes = total
	return "", nil
}

func (f tierFact) eligibility(st State, now time.Time, settings tieringapi.Settings, single bool) (tierCandidate, string) {
	cand := tierCandidate{tierTitle: f.tierTitle, Since: f.added}
	if _, ok := st.Tiering.Kept[f.key()]; ok {
		return cand, "Kept"
	}
	if _, ok := st.Leases[f.key()]; ok {
		return cand, "Busy"
	}
	if f.reason != "" {
		return cand, f.reason
	}
	if !f.played.IsZero() {
		cand.LastPlayed, cand.Since = &f.played, f.played
		if !single && !f.played.Before(now.AddDate(0, 0, -settings.IdleDays)) {
			return cand, "Recently played"
		}
	} else if !single {
		if f.added.IsZero() {
			return cand, "Import date unknown"
		}
		if !f.added.Before(now.AddDate(0, 0, -settings.UnplayedDays)) {
			return cand, "New"
		}
	}
	return cand, ""
}

func (s *Service) tierView(scan *tierScan, now time.Time) tierView {
	st := s.Store.Snapshot()
	t := st.Tiering
	v := tierView{Configured: true, DryRun: s.DryRun, Fast: scan.fast, Slow: scan.slow, Settings: t.settings(), Run: t.Run, Warning: scan.warning,
		Candidates: []tierCandidate{}, Skipped: []tierSkip{}, Kept: []tierTitle{}, Results: append([]tierResult{}, t.Results...)}
	if t.Job != nil {
		v.Job = &t.Job.tierProgress
	}
	for _, f := range scan.rows {
		if _, ok := t.Kept[f.key()]; ok {
			t.Kept[f.key()] = f.tierTitle
			continue
		}
		cand, reason := f.eligibility(st, now, v.Settings, false)
		if scan.warning != "" {
			reason = scan.warning
		}
		if reason != "" {
			v.Skipped = append(v.Skipped, tierSkip{f.tierTitle, reason})
			continue
		}
		v.Candidates = append(v.Candidates, cand)
	}
	for _, title := range t.Kept {
		v.Kept = append(v.Kept, title)
	}
	sort.Slice(v.Kept, func(i, j int) bool { return v.Kept[i].key() < v.Kept[j].key() })
	sort.SliceStable(v.Candidates, func(i, j int) bool {
		a, b := v.Candidates[i], v.Candidates[j]
		if a.Since.Equal(b.Since) {
			return a.SizeBytes > b.SizeBytes
		}
		return a.Since.Before(b.Since)
	})
	need := v.Settings.StopAtGB*archivetier.GB - v.Fast.FreeBytes
	available := v.Slow.FreeBytes - s.Config.Tiering.SlowMinFreeGB*archivetier.GB
	for i := range v.Candidates {
		c := &v.Candidates[i]
		if need > 0 && c.SizeBytes <= available {
			c.Next = true
			need -= c.SizeBytes
			available -= c.SizeBytes
		}
	}
	return v
}
