package engine

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/tastedata"
)

func rotationMovie(id int) Pick {
	return Pick{BrowseTitle: tastedata.BrowseTitle{Kind: "movie", ID: id}}
}

func TestRotationFallback(t *testing.T) {
	taste := &Taste{Owner: 11, Dir: t.TempDir()}
	now := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(taste.Dir, "decision-rank.json")
	r := empty("ok")
	r.poolOwner = taste.Owner
	r.moviePool = []Pick{rotationMovie(1)}
	r.Titles = []Pick{rotationMovie(2)}
	const valid = `{"version":1,"owner":11,"generated_at":"2026-01-01T00:00:00Z","personalized":[1],"unfamiliar":[]}`
	for name, data := range map[string]string{
		"malformed":          valid + "{",
		"oversized":          valid + strings.Repeat(" ", maxRankFile),
		"unsupported":        strings.Replace(valid, `"version":1`, `"version":2`, 1),
		"wrong owner":        strings.Replace(valid, `"owner":11`, `"owner":12`, 1),
		"future":             strings.Replace(valid, "2026-01-01", "2026-01-09", 1),
		"expired":            strings.Replace(valid, "2026-01-01T00:00:00", "2025-12-31T23:59:59", 1),
		"missing unfamiliar": strings.Replace(valid, `,"unfamiliar":[]`, "", 1),
		"missing ranking":    strings.Replace(valid, `"personalized":[1],`, "", 1),
		"duplicate ID":       strings.Replace(valid, "[1]", "[1,1]", 1),
		"invalid ID":         strings.Replace(valid, "[]", "[0]", 1),
		"too large ID":       strings.Replace(valid, "[1]", "[1,1000000000]", 1),
		"unavailable ID":     strings.Replace(valid, "[1]", "[2]", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if got := taste.WithRotation(r, now); !reflect.DeepEqual(got, r) {
				t.Fatal("invalid ranking altered the feed")
			}
		})
	}
	if err := os.WriteFile(path, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if got := taste.WithRotation(r, now); got.Rotation == nil || got.Rotation.Unfamiliar == nil {
		t.Fatal("valid ranking with an empty unfamiliar list rejected at seven days")
	}
	r.poolOwner++
	if got := taste.WithRotation(r, now); got.Rotation != nil {
		t.Fatal("exposed another household's movie pool")
	}
	r.poolOwner = taste.Owner
	r.Status = "unavailable"
	if got := taste.WithRotation(r, now); got.Rotation != nil {
		t.Fatal("used an unavailable feed")
	}
}

func TestRotationBounds(t *testing.T) {
	taste := &Taste{Owner: 11, Dir: t.TempDir()}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const rank = `{"version":1,"owner":11,"generated_at":"2026-01-01T00:00:00Z","personalized":[352,351,2,1],"unfamiliar":[2,352]}`
	if err := os.WriteFile(filepath.Join(taste.Dir, "decision-rank.json"), []byte(rank), 0600); err != nil {
		t.Fatal(err)
	}
	r := empty("ok")
	r.poolOwner = taste.Owner
	r.Hidden = []string{"movie:1"}
	r.Titles = []Pick{rotationMovie(2)}
	r.moviePool = []Pick{rotationMovie(0), rotationMovie(2)}
	for id := 1; id <= 352; id++ {
		r.moviePool = append(r.moviePool, rotationMovie(id))
	}
	got := taste.WithRotation(r, now)
	if got.Rotation == nil || len(got.Rotation.Movies) != 350 || got.Rotation.Movies[349].ID != 351 ||
		!slices.Equal(got.Rotation.Personalized, []int{351, 2}) || !slices.Equal(got.Rotation.Unfamiliar, []int{2}) {
		t.Fatal("movie cap must follow exclusions and deduplication")
	}
	r.moviePool[1].Reason = strings.Repeat("x", 1<<20)
	if got := taste.WithRotation(r, now); !reflect.DeepEqual(got, r) {
		t.Fatal("oversized rotation must fall back to ordinary discovery")
	}
}
