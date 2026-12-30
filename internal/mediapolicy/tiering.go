package mediapolicy

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/archivetier"
	"github.com/ficaa1/homelab-inventory/internal/mediapolicy/tieringapi"
)

type TierRoots struct {
	From string `json:"from"`
	To   string `json:"to"`
}
type TieringConfig struct {
	Enabled       bool                       `json:"enabled"`
	FastName      string                     `json:"fastName"`
	SlowName      string                     `json:"slowName"`
	SlowMinFreeGB int64                      `json:"slowMinFreeGB"`
	Roots         map[string]TierRoots       `json:"roots"`
	Mounts        []archivetier.MountMapping `json:"mounts"`
}

var tierKinds = []string{"radarr", "sonarr"}

func (c TieringConfig) validate(zone string) error {
	if !c.Enabled {
		return nil
	}
	if _, err := time.LoadLocation(zone); err != nil || zone == "" {
		return fmt.Errorf("invalid auto-move timezone")
	}
	if strings.TrimSpace(c.FastName) == "" || strings.TrimSpace(c.SlowName) == "" || c.SlowMinFreeGB < 0 || c.SlowMinFreeGB > 1e6 || len(c.Roots) != 2 {
		return fmt.Errorf("invalid auto-move configuration")
	}
	var paths, locations []string
	for _, kind := range tierKinds {
		roots := c.Roots[kind]
		for _, root := range []string{roots.From, roots.To} {
			local, err := seedMap(root, c.Mounts)
			if err != nil {
				return fmt.Errorf("invalid auto-move mapping")
			}
			for _, p := range paths {
				if seedUnder(root, p) || seedUnder(p, root) {
					return fmt.Errorf("overlapping auto-move roots")
				}
			}
			for _, p := range locations {
				if seedUnder(local, p) || seedUnder(p, local) {
					return fmt.Errorf("overlapping inspection paths")
				}
			}
			locations = append(locations, local)
			paths = append(paths, root)
		}
	}
	return nil
}

type tierWorker struct {
	// One admission or verification step at a time. Never held across polls.
	work sync.Mutex
	// Serialize library scans, including access to the Plex index.
	read   sync.Mutex
	plex   archivetier.State
	volume func(string) (archivetier.Volume, error)

	cacheMu       sync.Mutex
	cache         *tierScan
	version       uint64
	refreshDone   chan struct{}
	refreshCancel context.CancelFunc
	closed        bool
}

func waitTierLock(ctx context.Context, lock *sync.Mutex) bool {
	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for ctx.Err() == nil {
		if lock.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-retry.C:
		}
	}
	return false
}

type tierEntry struct {
	Kind      string `json:"kind"`
	ID        int    `json:"id"`
	Title     string `json:"title"`
	SizeBytes int64  `json:"sizeBytes"`
}

type tierTitle struct {
	tierEntry
	Year int `json:"year"`
}

func (t tierEntry) key() string { return archivetier.TitleKey(t.Kind, t.ID) }

type tierCandidate struct {
	tierTitle
	LastPlayed *time.Time `json:"lastPlayed,omitempty"`
	Since      time.Time  `json:"since"`
	Next       bool       `json:"next"`
}
type tierSkip struct {
	tierTitle
	Reason string `json:"reason"`
}
type tierProgress struct {
	tierEntry
	CopiedBytes int64     `json:"copiedBytes"`
	Phase       string    `json:"phase"`
	Started     time.Time `json:"started"`
	Error       string    `json:"error,omitempty"`
}
type tierJob struct {
	tierProgress
	Source          string           `json:"source"`
	Destination     string           `json:"destination"`
	Files           map[string]int64 `json:"files"`
	ProgressAt      time.Time        `json:"progressAt"`
	Resume          bool             `json:"resume,omitempty"`
	Single          bool             `json:"single,omitempty"`
	CommandBaseline []int            `json:"commandBaseline,omitempty"`
}
type tierRun struct {
	Active        bool `json:"active"`
	Manual        bool `json:"manual"`
	StopRequested bool `json:"stopRequested"`
}
type tierResult struct {
	tierEntry
	Result string    `json:"result"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

type tierState struct {
	Settings *tieringapi.Settings `json:"settings,omitempty"`
	Kept     map[string]tierTitle `json:"kept,omitempty"`
	Job      *tierJob             `json:"job,omitempty"`
	Run      *tierRun             `json:"run,omitempty"`
	Results  []tierResult         `json:"results,omitempty"`
	Actor    string               `json:"actor,omitempty"`
}

func (t tierState) settings() tieringapi.Settings {
	if t.Settings != nil {
		return *t.Settings
	}
	return tieringapi.DefaultSettings()
}

func (t tierState) valid() bool {
	if !t.settings().Valid() {
		return false
	}
	j := t.Job
	if j == nil {
		return true
	}
	if j.ID <= 0 || (j.Kind != "radarr" && j.Kind != "sonarr") || (j.Phase != "moving" && j.Phase != "checking" && j.Phase != "halted") ||
		j.Started.IsZero() || j.ProgressAt.IsZero() || j.SizeBytes <= 0 || !seedUnder(j.Source, j.Source) || !seedUnder(j.Destination, j.Destination) || filepath.Base(j.Source) != filepath.Base(j.Destination) || j.Source == j.Destination {
		return false
	}
	left := j.SizeBytes
	for name, size := range j.Files {
		if !seedRelative(name) || size < 0 || size > left {
			return false
		}
		left -= size
	}
	return left == 0
}

type tierDisk struct {
	Name       string `json:"name"`
	FreeBytes  int64  `json:"freeBytes"`
	TotalBytes int64  `json:"totalBytes"`
}
type tierView struct {
	Configured bool                `json:"configured"`
	DryRun     bool                `json:"dryRun"`
	Fast       tierDisk            `json:"fast"`
	Slow       tierDisk            `json:"slow"`
	Settings   tieringapi.Settings `json:"settings"`
	Candidates []tierCandidate     `json:"candidates"`
	Skipped    []tierSkip          `json:"skipped"`
	Kept       []tierTitle         `json:"kept"`
	Job        *tierProgress       `json:"job,omitempty"`
	Run        *tierRun            `json:"run,omitempty"`
	Results    []tierResult        `json:"results"`
	Warning    string              `json:"warning,omitempty"`
	Loading    bool                `json:"loading,omitempty"`
}

type tierSummary struct {
	Configured bool          `json:"configured"`
	Job        *tierProgress `json:"job"`
	Run        *tierRun      `json:"run"`
}
