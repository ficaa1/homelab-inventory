package mediapolicy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/archivetier"
	"github.com/ficaa1/homelab-inventory/internal/mediapolicy/tieringapi"
)

func (s *Service) handleTiering(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, reason string) { writeJSON(w, status, map[string]string{"error": reason}) }
	if r.Method == http.MethodGet && r.URL.Query().Get("summary") == "1" {
		summary := tierSummary{}
		if s.Config.Tiering.Enabled {
			summary = s.Store.tieringSummary()
		}
		writeJSON(w, 200, summary)
		return
	}
	if !s.Config.Tiering.Enabled {
		if r.Method == http.MethodGet {
			writeJSON(w, 200, map[string]bool{"configured": false})
		} else {
			fail(503, "Auto-move unavailable")
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 23*time.Second)
	defer cancel()
	now := time.Now().UTC()
	if r.Method != http.MethodGet {
		if s.DryRun {
			fail(409, "Dry run")
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/")
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			fail(400, "Invalid request")
			return
		}
		in, err := tieringapi.Decode(path, body, true)
		if err != nil {
			fail(400, err.Error())
			return
		}
		if in.RequestedBy == "" {
			in.RequestedBy = "mediapolicy bearer token"
		}
		switch path {
		case "tiering/move", "tiering/run", "tiering/dismiss":
			wait, stop := context.WithTimeout(ctx, 5*time.Second)
			locked := waitTierLock(wait, &s.tier.work)
			stop()
			if !locked {
				fail(409, "Busy")
				return
			}
			defer s.tier.work.Unlock()
		}
		err = s.changeTier(ctx, now, path, in)
		if err != nil {
			fail(409, err.Error())
			return
		}
		switch path {
		case "tiering/move", "tiering/run":
			writeJSON(w, 202, map[string]bool{"accepted": true})
			return
		case "tiering/stop", "tiering/dismiss":
			writeJSON(w, 200, map[string]bool{"ok": true})
			return
		}
	}
	cached, loading := s.previewTier(now, r.Method == http.MethodGet)
	scan, diskErr := s.tierDisks()
	if cached != nil {
		scan.rows, scan.warning = cached.rows, cached.warning
	}
	if diskErr != nil {
		scan.warning = diskErr.Error()
	}
	view := s.tierView(&scan, now)
	view.Loading = loading
	writeJSON(w, 200, view)
}

func (s *Service) changeTier(ctx context.Context, now time.Time, path string, in tieringapi.Request) error {
	if s.Store.WriteAllowed() != nil {
		return errTierSave
	}
	t := s.Store.Snapshot().Tiering
	key := archivetier.TitleKey(in.Kind, in.ID)
	detail := map[string]any{"actor": in.RequestedBy}
	switch path {
	case "tiering/settings":
		return s.saveTier("settings", detail, func(st *State) error {
			detail["before"], detail["after"] = st.Tiering.settings(), in.Settings
			st.Tiering.Settings = &in.Settings
			return nil
		})
	case "tiering/keep":
		title, kept := t.Kept[key]
		if in.Keep && !kept {
			// A keep can arrive before discovery knows the title's display name.
			title = tierTitle{tierEntry: tierEntry{Kind: in.Kind, ID: in.ID, Title: key}}
			s.tier.cacheMu.Lock()
			if scan := s.tier.cache; scan != nil {
				for _, f := range scan.rows {
					if f.key() == key {
						title = f.tierTitle
						break
					}
				}
			}
			s.tier.cacheMu.Unlock()
		}
		return s.saveTier("keep", detail, func(st *State) error {
			current, kept := st.Tiering.Kept[key]
			detail["before"], detail["after"], detail["key"] = kept, in.Keep, key
			if in.Keep {
				if kept {
					title = current
				}
				if st.Tiering.Kept == nil {
					st.Tiering.Kept = map[string]tierTitle{}
				}
				st.Tiering.Kept[key] = title
			} else {
				delete(st.Tiering.Kept, key)
			}
			return nil
		})
	case "tiering/move", "tiering/run":
		if t.Run != nil {
			return errors.New("Move in progress")
		}
		if path == "tiering/run" {
			key = ""
		}
		return s.startTier(ctx, now, true, key, in.RequestedBy)
	case "tiering/stop":
		return s.saveTier("stop", detail, func(st *State) error {
			if st.Tiering.Run == nil {
				return errors.New("No active run")
			}
			st.Tiering.Run.StopRequested = true
			return nil
		})
	case "tiering/dismiss":
		if t.Job == nil || t.Job.Phase != "halted" {
			return errors.New("No stopped move")
		}
		client := s.LibraryClients[t.Job.Kind]
		if client == nil {
			return errors.New("Commands unavailable")
		}
		cmds, err := client.SeedCommands(ctx)
		if err != nil {
			return errors.New("Commands unavailable")
		}
		for _, cmd := range cmds {
			if touches, known := commandScope(cmd, t.Job.tierEntry); moveCommand(cmd) && commandBusy(cmd) && (touches || !known) {
				return errors.New("Still moving")
			}
		}
		detail["job"] = t.Job
		return s.saveTier("dismiss", detail, func(st *State) error {
			st.Tiering.Job = nil
			st.Tiering.Run = nil
			st.Tiering.Actor = ""
			return nil
		})
	}
	return errors.New("Invalid request")
}
