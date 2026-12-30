package archivetier

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWholeShowPlayback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("after") || q.Has("user_id") {
			t.Error("limited history")
		}
		data := `{"recordsFiltered":3,"data":[{"id":1,"date":100,"stopped":250,"media_type":"episode","grandparent_rating_key":42,"parent_media_index":1},{"id":2,"date":200,"media_type":"episode","grandparent_rating_key":"42","parent_media_index":2},{"id":3,"date":"150","media_type":"movie","rating_key":"11"}]}`
		if q.Get("cmd") == "get_activity" {
			data = `{"stream_count":"1","sessions":[{"media_type":"episode","rating_key":"18","grandparent_rating_key":"42"}]}`
		}
		w.Write([]byte(`{"response":{"result":"success","data":` + data + "}}"))
	}))
	defer srv.Close()
	p := NewPlex(srv.URL, "fixture")
	played, err := p.LastPlayed(context.Background())
	if err != nil || len(played) != 2 || played["42"].Unix() != 250 || played["11"].Unix() != 150 {
		t.Fatalf("history %+v %v", played, err)
	}
	active, err := p.PlayingTitles(context.Background())
	if err != nil || !active["42"] || active["18"] {
		t.Fatalf("active %+v %v", active, err)
	}
}

func TestRecentPreservesArchiveHistoryParsing(t *testing.T) {
	const days = 2
	now := time.Unix(1_000_000, 0).UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("after") && (q.Get("after") != now.AddDate(0, 0, -days).Format("2006-01-02") || q.Get("length") != "100") {
			t.Error("archive history pagination changed")
		}
		data := `{"recordsFiltered":4,"data":[{"id":1,"date":990000,"rating_key":"0011"},{"id":2,"date":0},{"id":3,"date":-50},{"id":4,"date":980000,"media_type":"episode","grandparent_rating_key":42,"parent_media_index":0}]}`
		w.Write([]byte(`{"response":{"result":"success","data":` + data + `}}`))
	}))
	defer srv.Close()
	p := NewPlex(srv.URL, "fixture")
	recent, err := p.Recent(context.Background(), now, days)
	if err != nil || len(recent) != 2 || !recent["0011"] || !recent["42:s0"] {
		t.Fatalf("archive history changed: %+v %v", recent, err)
	}
	if _, err := p.LastPlayed(context.Background()); err == nil {
		t.Fatal("strict auto-move history accepted ambiguous identities and timestamps")
	}
}
