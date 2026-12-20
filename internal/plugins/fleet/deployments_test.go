package fleet

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

func deploymentHub(t *testing.T, n int) *Fleet {
	t.Helper()
	var overview map[string]any
	if err := json.Unmarshal(fixture(t, "overview"), &overview); err != nil {
		t.Fatal(err)
	}
	names := []string{"host-a", "workstation", "pc-wsl", "studio", "host-b"}
	var hosts []map[string]any
	for i, state := range []string{"synced", "available", "updating", "failed", "offline"} {
		h := map[string]any{
			"name": names[i], "deployment_state": state, "last_seen_at": "2026-12-01T09:10:00Z",
			"desired_snapshot": strings.Repeat("a", 64), "applied_snapshot": strings.Repeat("a", 64),
			"skill_count": 24 + i, "synced_commit": "old", "sync_skipped": "dirty checkout",
			"disk": map[string]int64{"total_bytes": 100e9, "free_bytes": 50e9},
		}
		if i == 0 {
			h["disk"] = map[string]int64{"total_bytes": 100e9, "free_bytes": 3e9}
		}
		if state == "failed" {
			h["deployment_error"] = "<Read-only> drive " + operatorToken
		}
		if state == "offline" {
			h["last_seen_at"], h["skill_count"] = nil, nil
		}
		hosts = append(hosts, h)
	}
	overview["hosts"] = hosts
	var backups []map[string]any
	for i := 0; i < n; i++ {
		backups = append(backups, map[string]any{"id": fmt.Sprintf("%032x", i+1), "path": fmt.Sprintf("skills/skill-%d/SKILL.md", i+1), "created_at": "2026-12-01T09:01:00Z"})
	}
	report := map[string]any{"backups": backups, "activity": []map[string]any{{"at": "2026-12-01T09:10:00Z", "summary": "Updated 2 skills"}},
		"managed_files": []map[string]any{
			{"kind": "instruction", "path": "AGENTS.md", "harness": "codex", "state": "verified", "content": readToken},
			{"kind": "setting", "path": "config.toml", "harness": "codex", "state": "verified", "content": operatorToken},
			{"kind": "setting", "path": "/unexpected/absolute/path"},
		},
		"items": []map[string]any{{"forceable": true, "path": "SKILL.md", "state": "drift"}}}
	skills := fixture(t, "skills")
	p, _ := actionHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/hosts", "/v1/overview":
			json.NewEncoder(w).Encode(overview)
		case "/v1/skills":
			w.Write(skills)
		case "/v1/proxy":
			w.WriteHeader(404)
		default:
			for _, h := range hosts {
				if r.URL.Path != "/v1/hosts/"+h["name"].(string) {
					continue
				}
				detail := map[string]any{"api_version": 1, "generated_at": overview["generated_at"], "policy": overview["policy"], "host": h}
				if h["last_seen_at"] != nil {
					detail["report"] = report
				}
				json.NewEncoder(w).Encode(detail)
				return
			}
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	return p
}

func TestDeploymentDashboard(t *testing.T) {
	p := deploymentHub(t, 2)
	for _, name := range []string{"overview", "hosts"} {
		v := checkedView(t, p, name, nil)
		if len(v.Actions) != 1 || v.Actions[0].ID != "sync_all" || !v.Actions[0].Direct || v.RefreshSeconds != 5 || v.Blocks[0].Title != "Hosts" {
			t.Fatal("missing immediate sync all or fast refresh")
		}
		for i, want := range []string{"Synced", "Update available", "Updating", "Failed", "Offline"} {
			item := v.Blocks[0].Items[i]
			if len(item.Badges) != 1 || item.Badges[0].Text != want || item.Action == nil || !item.Action.Direct || item.Action.ID != "sync_host" || item.Action.Values["host"] != item.Link.Params["name"] {
				t.Fatal("wrong deployment status or missed sync action", item)
			}
		}
		assertText(t, v.Blocks[0], "24 skills", "Never reported")
		assertText(t, v.Blocks[1], "Disk critical")
	}
	for _, name := range []string{"host-a", "studio", "host-b"} {
		v := checkedView(t, p, "host", url.Values{"name": {name}})
		if len(v.Actions) != 1 || v.Actions[0].ID != "sync_host" || v.Actions[0].Values["host"] != name || !v.Actions[0].Direct {
			t.Fatal("all host states must offer sync", v.Actions)
		}
		switch name {
		case "host-a":
			assertText(t, v, "Synced", "Installed skills", "Instructions", "Settings", "Backups", "Technical details", "Updated 2 skills")
		case "studio":
			assertText(t, v, "Failed", "Read-only drive [redacted]")
		case "host-b":
			assertText(t, v, "Offline", "Waiting for the first host report")
		}
	}
	v := checkedView(t, p, "host", url.Values{"name": {"host-a"}, "section": {"details"}})
	assertText(t, v, "Applied snapshot", "Desired snapshot", "Disk critical", "Providers", "Updates")
	for section, path := range map[string]string{"instructions": "AGENTS.md", "settings": "config.toml"} {
		v = checkedView(t, p, "host", url.Values{"name": {"host-a"}, "section": {section}})
		rows := v.Blocks[len(v.Blocks)-1].Items
		if len(rows) != 1 || rows[0].Title != path || rows[0].Subtitle != "codex" || rows[0].Badges[0].Text != "Verified" {
			t.Fatal("wrong managed files", rows)
		}
	}
	v = checkedView(t, p, "host", url.Values{"name": {"host-a"}, "section": {"skills"}})
	assertText(t, v, "lint-docs")
	for _, row := range v.Blocks[len(v.Blocks)-1].Items {
		if row.Link == nil || row.Link.View != "skill" {
			t.Fatal("missing skill link")
		}
	}
	alerts, err := p.Alerts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, alerts)
	assertText(t, alerts, "sync_failed", "studio failed to sync")
	p.operatorToken = ""
	v = checkedView(t, p, "overview", nil)
	if len(v.Actions) != 0 || v.Blocks[1].Items[0].Action != nil {
		t.Fatal("read-only view exposed actions")
	}
	assertText(t, v, "Fleet is read-only")
}

func TestBackupActionsStayWithFiles(t *testing.T) {
	p := deploymentHub(t, 200)
	params := url.Values{"name": {"host-a"}, "section": {"backups"}}
	for _, page := range []string{"1", "2", "3", "4", "5", "99999", "-5", "oops"} {
		params.Set("page", page)
		v := checkedView(t, p, "host", params)
		b := v.Blocks[len(v.Blocks)-1]
		if len(b.Items) != 40 || len(v.Blocks[len(v.Blocks)-2].Items) != 5 {
			t.Fatal("wrong page size")
		}
		for _, row := range b.Items {
			a := row.Action
			if a == nil || a.ID != "restore_backup" || !a.Destructive || a.Direct || a.Values["host"] != "host-a" || !strings.Contains(a.Confirm, row.Title) || !strings.Contains(a.Confirm, "Installed files stay unchanged") {
				t.Fatal("wrong restore offer", a)
			}
		}
		if page == "5" && b.Items[39].Action.Values["backup"] != fmt.Sprintf("%032x", 200) {
			t.Fatal("last backup unreachable")
		}
	}
	p.operatorToken = ""
	v := checkedView(t, p, "host", params)
	if v.Blocks[len(v.Blocks)-1].Items[0].Action != nil {
		t.Fatal("offered read-only restore")
	}
}

func TestDeploymentRequests(t *testing.T) {
	checkRequests(t, []requestCase{
		{"sync_all", nil, `{}`},
		{"sync_host", plugin.Config{"host": "host-a"}, `{"host":"host-a"}`},
		{"restore_backup", plugin.Config{"host": "host-a", "backup": "0123456789abcdef0123456789abcdef"}, `{"host":"host-a","backup":"0123456789abcdef0123456789abcdef"}`},
	})
	for id, input := range map[string]plugin.Config{"sync_host": {"host": "../bad"}, "restore_backup": {"host": "host-a", "backup": "../../SKILL.md"}} {
		if _, err := actionParams(id, input); err == nil {
			t.Errorf("%s accepted unsafe parameters", id)
		}
	}
}
