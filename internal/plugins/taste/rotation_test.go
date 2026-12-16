package taste

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
	"github.com/ficaa1/homelab-inventory/internal/plugins/taste/engine"
	"github.com/ficaa1/homelab-inventory/internal/plugins/taste/letterboxd"
	"github.com/ficaa1/homelab-inventory/internal/tastedata"
)

type rotationSource struct{ source }

func (rotationSource) WatchHistory(context.Context, int) ([]tastedata.WatchTitle, error) {
	return []tastedata.WatchTitle{{Title: "Movie 102", Kind: "movie", Year: 2001, Seconds: 600}}, nil
}

func (rotationSource) RecommendationAvailability(context.Context) (map[string]string, error) {
	return map[string]string{"movie:105": "available"}, nil
}

func TestTVRotationUsesFilteredModelAndCurrentHousehold(t *testing.T) {
	h := host{dir: t.TempDir()}
	ctx := context.Background()
	src := rotationSource{}
	p := New(h).(*Integration)
	p.SetRecommendationSource(src)
	if err := p.Configure(plugin.Config{"bindings": `{"one":{"owner":11}}`}); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	dir := filepath.Join(h.dir, "profiles", "one")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "letterboxd.json")
	film := letterboxd.Film{Title: "Movie 101", Year: "2001", Watched: true, Match: &tastedata.BrowseTitle{Kind: "movie", ID: 101, Title: "Movie 101", Year: "2001"}}
	if err := letterboxd.Save(profile, letterboxd.Profile{Version: 1, Owner: 11, ImportedAt: h.Now(), Films: []letterboxd.Film{film}}); err != nil {
		t.Fatal(err)
	}
	// Generate a current model stamp, then provide a deterministic wider pool.
	seed := engine.Taste{Owner: 11, Dir: dir, ProfilePath: profile, Source: src, History: src}
	if err := seed.Step(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	model := *seed.Model()
	for id := 1; id <= 106; id++ {
		title := tastedata.BrowseTitle{Kind: "movie", ID: id, Title: fmt.Sprintf("Movie %d", id), Year: "2001"}
		if id == 10 {
			title.Kind = "tv"
		}
		model.Picks = append(model.Picks, engine.TastePick{SuggestedTitle: tastedata.SuggestedTitle{BrowseTitle: title}})
	}
	model.Lanes = []engine.TasteLane{{Title: "Examples", Picks: []string{"movie:1", "movie:105"}}}
	b, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "taste-model.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	plain, err := p.Discovery(ctx, "one", false)
	if err != nil || len(plain.Titles) != 100 || plain.Rotation != nil {
		t.Fatalf("ordinary feed: %d titles, err %v", len(plain.Titles), err)
	}
	// Publish after the first request. No refresh or cache invalidation needed.
	rank := `{"version":1,"owner":11,"generated_at":"2026-01-01T00:00:00Z","personalized":[999,105,104,103,102,101,10,1],"unfamiliar":[999,101,105,10,106]}`
	path := filepath.Join(dir, "decision-rank.json")
	if err := os.WriteFile(path, []byte(rank), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.Hidden(ctx, "one", "movie", 103, true); err != nil {
		t.Fatal(err)
	}
	for _, refresh := range []bool{false, true} {
		r, err := p.Discovery(ctx, "one", refresh)
		if err != nil || r.Rotation == nil {
			t.Fatalf("rotation missing on refresh=%v: %v", refresh, err)
		}
		if len(r.Titles) != 100 || len(r.Lanes) != 1 || len(r.Lanes[0].Titles) != 2 {
			t.Fatal("original shelves changed")
		}
		got := r.Rotation
		if len(got.Movies) != 102 || got.Movies[0].ID != 1 || got.Movies[101].ID != 106 || got.Movies[100].Availability != "available" ||
			!slices.Equal(got.Personalized, []int{105, 104, 1}) || !slices.Equal(got.Unfamiliar, []int{105}) {
			t.Fatalf("order, eligibility or availability mismatch: count=%d, ranked=%v, unfamiliar=%v", len(got.Movies), got.Personalized, got.Unfamiliar)
		}
	}
	// Simulate the interval between a new verdict and a rebuilt model.
	if err := p.profiles["one"].feedback.Set("movie", 104, "pass", "Movie 104", "2001", h.Now()); err != nil {
		t.Fatal(err)
	}
	r, err := p.Discovery(ctx, "one", false)
	if err != nil || r.Rotation == nil || !slices.Equal(r.Rotation.Personalized, []int{105, 1}) || len(r.Rotation.Movies) != 101 {
		t.Fatal("new feedback bypassed by cached feed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r, err = p.Discovery(ctx, "one", false)
	if err != nil || r.Rotation != nil || len(r.Titles) != 100 {
		t.Fatal("removing the rank file did not immediately restore the normal feed")
	}
}
