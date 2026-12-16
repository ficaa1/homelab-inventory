package engine

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	maxRotationMovies = 350
	maxRankFile       = 64 << 10
)

// Rotation lets a TV vary the first few recommendations without changing
// the server's ordinary order. Only the engine supplies movie metadata.
type Rotation struct {
	Movies       []Pick `json:"movies"`
	Personalized []int  `json:"personalized"`
	Unfamiliar   []int  `json:"unfamiliar"`
}

type decisionRank struct {
	Version      int       `json:"version"`
	Owner        int       `json:"owner"`
	GeneratedAt  time.Time `json:"generated_at"`
	Personalized []int     `json:"personalized"`
	Unfamiliar   []int     `json:"unfamiliar"`
}

func (t *Taste) readRank(now time.Time) *decisionRank {
	path := filepath.Join(t.Dir, "decision-rank.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxRankFile {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRankFile+1))
	var rank decisionRank
	if err != nil || len(b) > maxRankFile || json.Unmarshal(b, &rank) != nil ||
		rank.Version != 1 || rank.Owner != t.Owner || rank.GeneratedAt.After(now) ||
		now.Sub(rank.GeneratedAt) > 7*24*time.Hour || len(rank.Personalized) == 0 || rank.Unfamiliar == nil {
		return nil
	}
	for _, list := range [][]int{rank.Personalized, rank.Unfamiliar} {
		seen := make(map[int]bool, len(list))
		for _, id := range list {
			if id <= 0 || id >= 1_000_000_000 || seen[id] {
				return nil
			}
			seen[id] = true
		}
	}
	return &rank
}

// WithRotation runs after household preferences have been applied. Read the
// optional ranking per request so publication, removal and expiry take effect
// even while the 30-minute feed cache is warm. Never modify that shared pool.
func (t *Taste) WithRotation(r Report, now time.Time) Report {
	r.Rotation = nil
	if r.Status != "ok" || t.Owner <= 0 || r.poolOwner != t.Owner || len(r.moviePool) == 0 {
		return r
	}
	rank := t.readRank(now)
	if rank == nil {
		return r
	}
	// A verdict can arrive before its background model rebuild finishes.
	verdicts, err := t.verdicts()
	if err != nil {
		return r
	}
	blocked := make(map[string]bool, len(r.Hidden)+len(verdicts))
	for _, k := range r.Hidden {
		blocked[k] = true
	}
	for k := range verdicts {
		blocked[k] = true
	}
	out := &Rotation{Unfamiliar: []int{}}
	eligible := make(map[int]bool)
	for _, p := range r.moviePool {
		if p.ID <= 0 || p.ID >= 1_000_000_000 || eligible[p.ID] || blocked[key("movie", p.ID)] {
			continue
		}
		eligible[p.ID] = true
		out.Movies = append(out.Movies, p)
		if len(out.Movies) == maxRotationMovies {
			break
		}
	}
	ranked := make(map[int]bool)
	for _, id := range rank.Personalized {
		if eligible[id] {
			out.Personalized = append(out.Personalized, id)
			ranked[id] = true
		}
	}
	if len(out.Personalized) == 0 {
		return r
	}
	for _, id := range rank.Unfamiliar {
		if ranked[id] {
			out.Unfamiliar = append(out.Unfamiliar, id)
		}
	}
	r.Rotation = out
	// Match the API's indented encoder plus trailing newline. Oversized
	// responses would otherwise make the TV discard even the normal feed.
	if b, err := json.MarshalIndent(r, "", "  "); err != nil || len(b)+1 > 1<<20 {
		r.Rotation = nil
	}
	return r
}
