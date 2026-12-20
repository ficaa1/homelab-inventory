package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

const previewSingle = `{"api_version":1,"generated_at":"2026-12-01T09:15:00Z","source":{"name":"lint","url":"https://github.com/acme/skills","glob":"skills/lint/SKILL.md","manifest":null},
"name_taken":false,"skills":[{"name":"lint","description":"Lint <docs>.","files":3}],"skill_md":"---\nname: lint\n---\nUse <this> -> that.\n","collisions":[]}`

func TestPreviewSource(t *testing.T) {
	answer := previewSingle
	status := 200
	var asked url.Values
	p, _ := actionHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/source-preview" {
			t.Error("preview used an unexpected route")
		}
		asked = r.URL.Query()
		w.WriteHeader(status)
		fmt.Fprint(w, answer)
	})
	preview := func(link string) (plugin.View, error) {
		t.Helper()
		v, err := p.Action(t.Context(), "preview_source", plugin.Config{"url": link})
		if err == nil {
			if _, err := plugin.ValidateView(v, p.Manifest()); err != nil {
				t.Fatal(err)
			}
			assertPrivate(t, v)
		}
		return v, err
	}

	v, err := preview(" https://github.com/acme/skills/tree/main/skills/lint?tab=readme-ov-file#usage")
	if err != nil {
		t.Fatal(err)
	}
	if asked.Get("url") != "https://github.com/acme/skills/tree/main/skills/lint" || len(asked) != 1 {
		t.Fatal("preview sent the wrong link", asked)
	}
	if v.Title != "Preview: lint" || v.RefreshSeconds != 0 {
		t.Fatal("wrong preview title or refresh", v.Title, v.RefreshSeconds)
	}
	code := v.Blocks[len(v.Blocks)-1]
	if code.Type != "code" || code.Text != "---\nname: lint\n---\nUse <this> -> that.\n" {
		t.Fatal("single skill preview should show SKILL.md verbatim", code)
	}
	if repo := v.Blocks[0].Items[0]; repo.Title != "github.com/acme/skills" || repo.Subtitle != "Selects skills/lint/SKILL.md" || repo.Meta != "3 files" || repo.Link.Href != asked.Get("url") {
		t.Fatal("the source row should name the repository, selection and files, and link to the link", repo)
	}
	if len(v.Actions) != 1 || v.Actions[0].ID != "add_trial_source" || v.Actions[0].Values["url"] != asked.Get("url") || v.Actions[0].Fields[1].Default != "lint" {
		t.Fatal("preview should offer the trial for the same link", v.Actions)
	}

	answer = `{"api_version":1,"generated_at":"2026-12-01T09:15:00Z","source":{"name":"acme-skills","url":"https://github.com/acme/skills","glob":null,"manifest":".claude-plugin/plugin.json"},
"name_taken":true,"skills":[{"name":"lint","description":"Lint.","files":1},{"name":"tidy","description":"Tidy <up>.","files":2}],"skill_md":null,"collisions":[]}`
	if v, err = preview("https://github.com/acme/skills"); err != nil {
		t.Fatal(err)
	}
	assertText(t, v, "Listed in .claude-plugin/plugin.json", "2 skills", "A source named acme-skills already exists", "Tidy up.", "2 files", "these 2 skills")
	if v.Blocks[len(v.Blocks)-1].Type != "list" || len(v.Actions) != 1 {
		t.Fatal("repository preview should list skills and still offer the trial", v.Blocks)
	}

	answer = strings.Replace(answer, `"collisions":[]`, `"collisions":[{"skill":"lint","with":"own"},{"skill":"tidy","with":"example-skills"}]`, 1)
	if v, err = preview("https://github.com/acme/skills"); err != nil {
		t.Fatal(err)
	}
	assertText(t, v, "lint (your own skills), tidy (from example-skills)", "can't start a trial", "one at a time")
	if len(v.Actions) != 0 {
		t.Fatal("a preview with name clashes offered the trial")
	}
	answer = strings.Replace(answer, `{"skill":"lint","with":"own"},`, "", 1)
	if v, err = preview("https://github.com/acme/skills"); err != nil {
		t.Fatal(err)
	}
	assertText(t, v, "The source example-skills already has a skill named tidy.")

	status, answer = 422, `{"error":{"code":"invalid_param","field":"url","message":"No skills found at this link."}}`
	_, err = preview("https://github.com/acme/empty")
	var field *plugin.FieldError
	if !errors.As(err, &field) || field.Key != "url" || field.Message != "No skills found at this link." {
		t.Fatal("hub link errors should land on the link field", err)
	}
	status, answer = 404, `{"error":{"code":"not_found","message":"Not found."}}`
	if _, err = preview("https://github.com/acme/skills"); err == nil || !strings.Contains(err.Error(), "Update fleet on the hub") {
		t.Fatal("an older hub should say it can't preview", err)
	}
}

func filesHub(t *testing.T, files map[string]string) *Fleet {
	t.Helper()
	p, _ := actionHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/skills":
			w.Write(fixture(t, "skills"))
		case "/v1/skill-files":
			body, ok := files[r.URL.RawQuery]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":"not_found","message":"Not found."}}`)
				return
			}
			fmt.Fprint(w, body)
		default:
			t.Error("unexpected route", r.URL.Path)
		}
	})
	return p
}

func filesReply(t *testing.T, id, shown, content string, editable bool) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"api_version": 1, "generated_at": "2026-12-01T09:15:00Z",
		"skill": map[string]any{"id": id}, "truncated": false,
		"files": []map[string]any{{"path": "SKILL.md", "size": 40}, {"path": "references/notes.md", "size": 3000}, {"path": "logo.png", "size": 400000}},
		"file":  map[string]any{"path": shown, "size": len(content), "sha256": strings.Repeat("ab", 32), "content": content, "editable": editable}})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSkillFilesAndEditOffer(t *testing.T) {
	skill := "---\nname: read-notes\n---\nKeep <notes> -> short.\n"
	p := filesHub(t, map[string]string{
		"id=read-notes":                               filesReply(t, "read-notes", "SKILL.md", skill, true),
		"id=read-notes&path=empty.md":                 filesReply(t, "read-notes", "empty.md", " \n", true),
		"id=read-notes&path=references%2Fnotes.md":    filesReply(t, "read-notes", "references/notes.md", "Notes "+readToken+"\n", true),
		"id=example-skills%2Flint-docs":               filesReply(t, "example-skills/lint-docs", "SKILL.md", skill, false),
		"id=example-skills%2Fsort-notes&path=big.bin": `{"api_version":1,"generated_at":"2026-12-01T09:15:00Z","files":[{"path":"big.bin","size":400000}],"file":{"path":"big.bin","size":400000,"sha256":null,"content":null,"editable":false},"truncated":false}`,
	})

	v := checkedView(t, p, "skill", url.Values{"id": {"read-notes"}, "origin": {"own"}})
	files, code := v.Blocks[2], v.Blocks[3]
	if files.Title != "Files" || len(files.Items) != 3 || len(files.Items[0].Badges) != 1 || files.Items[0].Link != nil {
		t.Fatal("the shown file should be marked, not linked", files)
	}
	if link := files.Items[1].Link; link == nil || link.View != "skill" || link.Params["path"] != "references/notes.md" || link.Params["origin"] != "own" || link.Params["id"] != "read-notes" {
		t.Fatal("file links should keep the skill and its filter", link)
	}
	if files.Items[1].Meta != "2.9 KiB" || files.Items[2].Meta != "390.6 KiB" {
		t.Fatal("wrong file sizes", files.Items[1].Meta, files.Items[2].Meta)
	}
	if code.Type != "code" || code.Title != "SKILL.md" || code.Text != skill {
		t.Fatal("SKILL.md should be shown verbatim", code)
	}
	var edit *plugin.ActionSpec
	for i, a := range v.Actions {
		if a.ID == "edit_skill_file" {
			edit = &v.Actions[i]
		}
	}
	if edit == nil || edit.Label != "Edit SKILL.md" || edit.Submit != "Publish" || edit.Values["path"] != "SKILL.md" || edit.Values["skill"] != "read-notes" ||
		edit.Values["sha256"] != strings.Repeat("ab", 32) || edit.Fields[3].Default != skill {
		t.Fatal("own skills should offer an edit of the shown version", edit)
	}

	v = checkedView(t, p, "skill", url.Values{"id": {"read-notes"}, "path": {"references/notes.md"}})
	if code = v.Blocks[len(v.Blocks)-1]; code.Text != "Notes [redacted]\n" {
		t.Fatal("tokens in files should be redacted", code.Text)
	}
	for _, a := range v.Actions {
		if a.ID == "edit_skill_file" {
			t.Fatal("a redacted file must not be offered for editing")
		}
	}

	v = checkedView(t, p, "skill", url.Values{"id": {"read-notes"}, "path": {"empty.md"}})
	for _, a := range v.Actions {
		if a.ID == "edit_skill_file" {
			t.Fatal("a blank file can't be offered with a required default")
		}
	}

	v = checkedView(t, p, "skill", url.Values{"id": {"example-skills/lint-docs"}})
	if len(v.Actions) != 1 || v.Actions[0].ID != "set_skill_mode" || v.Blocks[len(v.Blocks)-1].Text != skill {
		t.Fatal("third-party skills are shown but not editable", v.Actions)
	}

	v = checkedView(t, p, "skill", url.Values{"id": {"read-notes"}, "path": {"gone.md"}})
	assertText(t, v, "no file named gone.md anymore")
	if v.Blocks[len(v.Blocks)-1].Text != skill {
		t.Fatal("a missing file should fall back to SKILL.md")
	}

	v = checkedView(t, p, "skill", url.Values{"id": {"example-skills/sort-notes"}, "path": {"big.bin"}})
	assertText(t, v, "big.bin is larger than 256 KiB")

	v = checkedView(t, p, "skill", url.Values{"id": {"example-skills/sort-notes"}})
	assertText(t, v, "The hub has no files for this skill.")

	for _, path := range []string{"../fleet.toml", "/etc/passwd", "a\\b"} {
		v = checkedView(t, p, "skill", url.Values{"id": {"read-notes"}, "path": {path}})
		if len(v.Blocks) != 1 || v.Blocks[0].Type != "notice" {
			t.Fatal("unsafe path reached the hub", path)
		}
	}
}

func TestEditSkillFileLocalValidation(t *testing.T) {
	p, _ := actionHub(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid request reached hub") })
	good := plugin.Config{"skill": "read-notes", "path": "SKILL.md", "sha256": strings.Repeat("0a", 32), "content": "x"}
	for key, value := range map[string]string{"skill": "bad skill", "path": "../x", "sha256": "abc"} {
		in := plugin.Config{}
		for k, v := range good {
			in[k] = v
		}
		in[key] = value
		if _, err := p.Action(t.Context(), "edit_skill_file", in); err == nil || !strings.Contains(err.Error(), "Open the file again") {
			t.Error("accepted a bad", key)
		}
	}
}
