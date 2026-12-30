package mediapolicy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/archivetier"
	"github.com/ficaa1/homelab-inventory/internal/mediapolicy/tieringapi"
)

var errTierSave = errors.New("Could not save progress")

func (s *Service) saveTier(action string, detail any, change func(*State) error) error {
	if err := s.Store.updateTier(action, detail, change); err != nil {
		if s.Store.WriteAllowed() != nil {
			return errTierSave
		}
		return err
	}
	return nil
}

func (s *Service) tierWindow(settings tieringapi.Settings, now time.Time) bool {
	if !settings.Enabled {
		return false
	}
	if settings.Start == settings.End {
		return true
	}
	cfg := s.Config.Archive
	cfg.Start, cfg.End = settings.Start, settings.End
	open, _ := cfg.Window(now)
	return open
}

func tierGate(st State) error {
	switch {
	case st.ArchivePaused:
		return errors.New("Paused by owner")
	case st.Seeding.holds():
		return errors.New("Seeding move busy")
	case st.Tiering.Job != nil:
		if st.Tiering.Job.Phase == "halted" {
			return errors.New("Needs attention")
		}
		return errors.New("Move in progress")
	}
	return nil
}

// tierTick performs one observation, then at most one new admission. No lock
// shared with archive cycles or GET requests is held while Arr copies files.
func (s *Service) tierTick(ctx context.Context, now time.Time) error {
	return s.tierStep(ctx, now, false)
}

// RunTierChecks polls active moves independently of archive cycles and stops
// the preview refresh when the service shuts down.
func (s *Service) RunTierChecks(ctx context.Context, report func(error)) {
	defer s.stopTierRefresh()
	if !s.Config.Tiering.Enabled {
		return
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			err := s.tierStep(checkCtx, time.Now().UTC(), true)
			cancel()
			if err != nil && ctx.Err() == nil {
				report(err)
			}
		}
	}
}

func (s *Service) tierStep(ctx context.Context, now time.Time, activeOnly bool) error {
	if !s.Config.Tiering.Enabled || s.DryRun || ctx.Err() != nil || !s.tier.work.TryLock() {
		return nil
	}
	defer s.tier.work.Unlock()
	if s.Store.WriteAllowed() != nil {
		return errTierSave
	}
	t := s.Store.Snapshot().Tiering
	if activeOnly && t.Job == nil {
		return nil
	}
	if j := t.Job; j != nil {
		if j.Phase == "halted" {
			return nil
		}
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.checkTier(checkCtx, now, j)
		cancel()
		if err != nil {
			return err
		}
		t = s.Store.Snapshot().Tiering
		if t.Job != nil || t.Run == nil {
			return nil
		}
	}
	manual := t.Run != nil && t.Run.Manual
	if t.Run == nil && !s.tierWindow(t.settings(), now) {
		return nil
	}
	err := s.startTier(ctx, now, manual, "", t.Actor)
	if err != nil && t.Run != nil && s.Store.Snapshot().Tiering.Job == nil {
		if e := s.saveTier("end", map[string]string{"reason": err.Error()}, func(st *State) error {
			st.Tiering.Run = nil
			st.Tiering.Actor = ""
			return nil
		}); e != nil {
			return e
		}
	}
	if errors.Is(err, errTierSave) {
		return err
	}
	return nil
}

func (s *Service) startTier(ctx context.Context, now time.Time, manual bool, single, actor string) error {
	st := s.Store.Snapshot()
	if st.Tiering.Run != nil && st.Tiering.Run.StopRequested {
		return errors.New("Stopped by owner")
	}
	if err := tierGate(st); err != nil {
		return err
	}
	started := time.Now()
	if s.DryRun || s.Store.WriteAllowed() != nil {
		return errors.New("Changes are paused")
	}
	settings := st.Tiering.settings()
	if !manual && !s.tierWindow(settings, now) {
		return errors.New("Outside schedule")
	}
	disks, err := s.tierDisks()
	if err != nil {
		return err
	}
	if single == "" {
		if disks.fast.FreeBytes >= settings.StopAtGB*archivetier.GB {
			return errors.New("Enough free space")
		}
		if !manual && st.Tiering.Run == nil && disks.fast.FreeBytes >= settings.StartBelowGB*archivetier.GB {
			return errors.New("Enough free space")
		}
	}
	if !waitTierLock(ctx, &s.tier.read) {
		return errors.New("Check interrupted")
	}
	scan := s.readTier(ctx, now)
	s.tier.read.Unlock()
	if ctx.Err() != nil {
		return errors.New("Check interrupted")
	}
	if scan.warning != "" {
		return errors.New(scan.warning)
	}
	facts := make(map[string]tierFact, len(scan.rows))
	for _, f := range scan.rows {
		facts[f.key()] = f
	}
	if single != "" {
		f, ok := facts[single]
		if !ok {
			return errors.New("Title unavailable")
		}
		if _, reason := f.eligibility(s.Store.Snapshot(), now, settings, true); reason != "" {
			return errors.New(reason)
		}
		_, err := s.beginTier(ctx, now.Add(time.Since(started)), f, manual, true, actor)
		return err
	}
	var refused error
	for _, row := range s.tierView(scan, now).Candidates {
		retry, err := s.beginTier(ctx, now.Add(time.Since(started)), facts[row.key()], manual, false, actor)
		if !retry {
			return err
		}
		if refused == nil {
			refused = err
		}
	}
	if refused != nil {
		return refused
	}
	return errors.New("No eligible titles")
}

// beginTier returns retry=true only for a title-specific refusal before intent.
func (s *Service) beginTier(ctx context.Context, now time.Time, f tierFact, manual, single bool, actor string) (bool, error) {
	started := time.Now()
	if ctx.Err() != nil {
		return false, errors.New("Check interrupted")
	}
	release, err := s.Store.Acquire(f.key(), "tiering")
	if err != nil {
		if s.Store.WriteAllowed() != nil {
			return false, errTierSave
		}
		return true, errors.New("Busy")
	}
	defer release()
	// A long listing may have overlapped an import or a new stream. Re-read
	// the selected title and its exact tree under the title lease.
	c := s.LibraryClients[f.Kind]
	path, err := c.LibraryPath(ctx, f.ID)
	if err != nil {
		return false, errors.New("Library unavailable")
	}
	if path != f.source {
		return true, errors.New("Library changed")
	}
	disks, err := s.tierDisks()
	if err != nil {
		return false, err
	}
	if reason, err := s.inspectTier(ctx, &f, disks.sourceDevice); err != nil || reason != "" {
		if err != nil {
			return false, err
		}
		return true, errors.New(reason)
	}
	st := s.Store.Snapshot()
	settings := st.Tiering.settings()
	if !single {
		if disks.fast.FreeBytes >= settings.StopAtGB*archivetier.GB || !manual && st.Tiering.Run == nil && disks.fast.FreeBytes >= settings.StartBelowGB*archivetier.GB {
			return false, errors.New("Enough free space")
		}
		if f.played.IsZero() && (f.added.IsZero() || !f.added.Before(now.AddDate(0, 0, -settings.UnplayedDays))) {
			return true, errors.New("New")
		}
	}
	if disks.slow.FreeBytes-f.SizeBytes < s.Config.Tiering.SlowMinFreeGB*archivetier.GB {
		return true, errors.New("Not enough space")
	}
	if reason, err := s.tierActivity(ctx, &f); err != nil || reason != "" {
		if err != nil {
			return false, err
		}
		return true, errors.New(reason)
	}
	if ctx.Err() != nil {
		return false, errors.New("Check interrupted")
	}
	now = now.Add(time.Since(started))
	j := &tierJob{tierProgress: tierProgress{tierEntry: f.tierEntry, Started: now, Phase: "moving"}, Source: f.source, Destination: f.destination, Files: f.files, ProgressAt: now, Single: single, CommandBaseline: f.baseline}
	if !manual {
		actor = "schedule"
	}
	retry := false
	err = s.saveTier("intent", map[string]any{"actor": actor, "job": j}, func(st *State) error {
		if err := tierGate(*st); err != nil {
			return err
		}
		if st.Tiering.Run != nil && st.Tiering.Run.StopRequested {
			return errors.New("Stopped by owner")
		}
		if !manual && !s.tierWindow(st.Tiering.settings(), now) {
			return errors.New("Outside schedule")
		}
		if _, ok := st.Tiering.Kept[f.key()]; ok {
			retry = true
			return errors.New("Kept")
		}
		if st.Leases[f.key()].Owner != "tiering" {
			retry = true
			return errors.New("Busy")
		}
		st.Tiering.Job = clone(j)
		if st.Tiering.Run == nil {
			st.Tiering.Run = &tierRun{Active: true, Manual: manual}
		}
		st.Tiering.Actor = actor
		return nil
	})
	if err != nil {
		return retry && !errors.Is(err, errTierSave), err
	}
	// The intent is the replay barrier. Only this call site sends the editor PUT.
	moveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	err = c.MoveSeedLibrary(moveCtx, f.ID, filepath.Dir(j.Destination))
	cancel()
	// A preview fetched during the editor call may still show the old path.
	s.invalidateTier("")
	if err != nil {
		return false, s.finishTier(now, j, "Move request failed")
	}
	return false, nil
}

func (s *Service) tierActivity(ctx context.Context, f *tierFact) (string, error) {
	c := s.LibraryClients[f.Kind]
	queue, err := c.Queue(ctx)
	if err != nil {
		return "", errors.New("Queue unavailable")
	}
	cmds, err := c.SeedCommands(ctx)
	if err != nil {
		return "", errors.New("Commands unavailable")
	}
	playing, err := s.TierPlex.PlayingTitles(ctx)
	if err != nil {
		return "", errors.New("Playback unknown")
	}
	return f.activity(queue, cmds, playing), nil
}

func (s *Service) finishTier(now time.Time, j *tierJob, reason string) error {
	result := tierResult{tierEntry: j.tierEntry, Result: "done", At: now, Reason: reason}
	if reason != "" {
		result.Result = "failed"
		j.Phase = "halted"
		j.Error = reason
	}
	err := s.saveTier(result.Result, result, func(st *State) error {
		t := &st.Tiering
		t.Results = append([]tierResult{result}, t.Results...)
		t.Results = t.Results[:min(20, len(t.Results))]
		t.Job = nil
		if reason != "" {
			t.Job = j
		}
		if reason != "" || j.Single || t.Run == nil || t.Run.StopRequested {
			t.Run = nil
			t.Actor = ""
		}
		return nil
	})
	if err == nil && reason == "" {
		s.invalidateTier(j.key())
	}
	return err
}

// tierTree accepts an absent title directory only under a verified mount.
// A missing or unreadable mount is never evidence that a source was emptied.
func (s *Service) tierTree(ctx context.Context, app string) (map[string]int64, error) {
	local, err := seedMap(app, s.Config.Tiering.Mounts)
	if err != nil {
		return nil, err
	}
	if _, err = os.Lstat(local); os.IsNotExist(err) {
		return map[string]int64{}, nil
	}
	tree, err := (archivetier.LocalFilesystem{}).WalkContext(ctx, local)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, file := range tree {
		rel, err := filepath.Rel(local, file.Path)
		if err != nil || !seedRelative(rel) {
			return nil, fmt.Errorf("unsafe library file")
		}
		out[rel] = file.Size
	}
	return out, nil
}

func (s *Service) checkTier(ctx context.Context, now time.Time, j *tierJob) error {
	halt := func(reason string) error {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return s.finishTier(now, j, reason)
	}
	stalled := now.Sub(j.ProgressAt) >= 30*time.Minute
	recheck := func(reason string) error {
		if stalled {
			return halt(reason)
		}
		return nil
	}
	roots := s.Config.Tiering.Roots[j.Kind]
	c := s.LibraryClients[j.Kind]
	if c == nil || j.Source == roots.From || !seedUnder(j.Source, roots.From) || filepath.Dir(j.Destination) != roots.To {
		return halt("Library changed")
	}
	if _, err := s.tierDisks(); err != nil {
		return recheck("Check disk mounts")
	}
	path, err := c.LibraryPath(ctx, j.ID)
	if err != nil {
		return recheck("Check library path")
	}
	if path != j.Source && path != j.Destination {
		return halt("Check library path")
	}
	cmds, err := c.SeedCommands(ctx)
	if err != nil {
		return recheck("Commands unavailable")
	}
	var active, found, unknown bool
	for _, cmd := range cmds {
		if !moveCommand(cmd) {
			continue
		}
		baseline := slices.Contains(j.CommandBaseline, cmd.ID)
		if baseline && !commandBusy(cmd) {
			continue
		}
		touches, known := commandScope(cmd, j.tierEntry)
		if !known {
			unknown = true
			continue
		}
		if !touches {
			continue
		}
		found = true
		if dst := cmd.Body.Destination; dst != "" && strings.TrimRight(dst, "/") != roots.To {
			return halt("Check destination")
		}
		switch cmd.Status {
		case "queued", "started", "running":
			active = true
		case "completed":
		case "failed", "aborted", "cancelled":
			return halt("Move failed")
		default:
			unknown = true
		}
	}
	if j.Resume && path == j.Source && !found && !unknown {
		return halt("Move not confirmed")
	}
	dst, err := s.tierTree(ctx, j.Destination)
	if err != nil {
		return recheck("Check destination")
	}
	var copied int64
	complete := true
	for rel, size := range j.Files {
		got, ok := dst[rel]
		if !ok || got != size {
			complete = false
		}
		partial := int64(0)
		temp := rel + ".partial~"
		if _, exact := j.Files[temp]; !exact {
			partial = dst[temp]
		}
		got = max(got, partial)
		if got > size {
			return halt("File size changed")
		}
		copied += got
	}
	if complete && !active && !unknown && path == j.Destination {
		src, err := s.tierTree(ctx, j.Source)
		if err != nil {
			return recheck("Check source")
		}
		if len(src) == 0 {
			return s.finishTier(now, j, "")
		}
	}
	if ctx.Err() != nil {
		return recheck("Check interrupted")
	}
	if copied > j.CopiedBytes {
		j.ProgressAt = now
	}
	j.CopiedBytes = copied
	if !unknown || found || path == j.Destination {
		j.Resume = false
	}
	if complete || !active && path == j.Destination {
		j.Phase = "checking"
	} else {
		j.Phase = "moving"
	}
	if !active && now.Sub(j.ProgressAt) >= 30*time.Minute {
		if unknown {
			return halt("Move not confirmed")
		}
		return halt("Move stalled")
	}
	if s.Store.observeTier(now, j) != nil {
		return errTierSave
	}
	return nil
}
