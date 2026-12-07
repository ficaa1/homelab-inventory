package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

// The hub shows skill files up to 256 KiB.
const maxShown = 256 << 10

// redact removes the plugin's tokens from file contents, which are shown and
// edited verbatim rather than cleaned like other hub text.
func (p *Fleet) redact(s string) string {
	for _, token := range []string{p.readToken, p.operatorToken} {
		if token != "" {
			s = strings.ReplaceAll(s, token, "[redacted]")
		}
	}
	return s
}

func fileSize(n int64) string {
	switch {
	case n < 1<<10:
		return plural(int(n), "byte", "bytes")
	case n < 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " KiB"
	default:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MiB"
	}
}

type previewResponse struct {
	envelope
	Source *struct {
		Name, URL      string
		Glob, Manifest *string
	}
	NameTaken bool `json:"name_taken"`
	Skills    []struct {
		Name, Description string
		Files             int
	}
	SkillMD    *string `json:"skill_md"`
	Collisions []struct{ Skill, With string }
}

// previewSource asks the hub what a link would add. The hub clones the link
// and discards the clone, so nothing changes until the trial starts.
func (p *Fleet) previewSource(ctx context.Context, link string) (plugin.View, error) {
	var d previewResponse
	err := p.get(ctx, "source-preview?"+url.Values{"url": {link}}.Encode(), p.operatorToken, &d)
	var failure *hubError
	if errors.As(err, &failure) {
		switch {
		case failure.status == http.StatusUnprocessableEntity && failure.field == "url":
			return plugin.View{}, badField("url", failure.message)
		case failure.status == http.StatusNotFound:
			return plugin.View{}, errors.New("This hub can't preview links. Update fleet on the hub, then try again.")
		}
	}
	if err != nil {
		return plugin.View{}, err
	}
	if d.Source == nil || !sourceID.MatchString(d.Source.Name) || len(d.Skills) == 0 {
		return plugin.View{}, errResponse
	}
	return p.previewView(d, link), nil
}

func (p *Fleet) previewView(d previewResponse, link string) plugin.View {
	s, n := d.Source, len(d.Skills)
	single := d.SkillMD != nil && n == 1
	v := plugin.View{Title: "Preview: " + s.Name, UpdatedAt: d.Generated}
	// One list row instead of stats tiles: repository paths and globs are too
	// long for a tile's large value text, especially two to a row on phones.
	repo := plugin.Item{Title: strings.TrimPrefix(p.word(s.URL), "https://"), Meta: plural(n, "skill", "skills"), Link: &plugin.Link{Href: link}}
	if single {
		repo.Meta = plural(d.Skills[0].Files, "file", "files")
	}
	if s.Glob != nil {
		repo.Subtitle = "Selects " + p.word(*s.Glob)
	} else if s.Manifest != nil {
		repo.Subtitle = "Listed in " + p.word(*s.Manifest)
	}
	blocks := []plugin.Block{{Type: "list", Items: []plugin.Item{repo}}}
	if d.NameTaken {
		blocks = append(blocks, notice("warn", "A source named "+s.Name+" already exists. Enter another source name when you start the trial."))
	}
	if len(d.Collisions) > 0 {
		blocks = append(blocks, notice("warn", p.clashes(d, single)))
	}
	if single {
		blocks = append(blocks, plugin.Block{Type: "code", Title: "SKILL.md", Text: p.redact(*d.SkillMD)})
	} else {
		list := plugin.Block{Type: "list", Title: "Skills"}
		for _, k := range d.Skills {
			list.Items = append(list.Items, plugin.Item{Title: p.word(k.Name), Subtitle: p.clean(k.Description, 300), Meta: plural(k.Files, "file", "files")})
		}
		blocks = append(blocks, list)
	}
	if len(d.Collisions) == 0 {
		confirm := "Start a trial of these " + strconv.Itoa(n) + " skills? The hosts you choose install them at their next sync."
		if n == 1 {
			confirm = "Start a trial of " + p.clean(d.Skills[0].Name, 120) + "? The hosts you choose install it at their next sync."
		}
		p.offer(&v, "add_trial_source", "", confirm, plugin.Config{"url": link}, plugin.Config{"name": s.Name})
	}
	actionData, _ := json.Marshal(v.Actions)
	v.Blocks = fitBlocks(blocks, len(actionData))
	return v
}

// clashes explains why a link can't start a trial: fleet can't install two
// skills with the same name.
func (p *Fleet) clashes(d previewResponse, single bool) string {
	from := func(with string) string {
		if with == "own" {
			return "your own skills"
		}
		return "from " + p.word(with)
	}
	const why = " Fleet can't install two skills with the same name, so this link can't start a trial."
	if len(d.Collisions) == 1 {
		c := d.Collisions[0]
		if c.With == "own" {
			return "Your own skills already have a skill named " + p.word(c.Skill) + "." + why
		}
		return "The source " + p.word(c.With) + " already has a skill named " + p.word(c.Skill) + "." + why
	}
	var names []string
	for i, c := range d.Collisions {
		if i == 8 {
			names = append(names, fmt.Sprintf("%d more", len(d.Collisions)-i))
			break
		}
		names = append(names, p.word(c.Skill)+" ("+from(c.With)+")")
	}
	text := "The fleet already has skills with these names: " + strings.Join(names, ", ") + "." + why
	if !single {
		text += " Link the other skills' folders one at a time instead."
	}
	return text
}

type filesResponse struct {
	envelope
	Files *[]struct {
		Path string
		Size int64
	}
	File *struct {
		Path     string
		Size     int64
		SHA256   *string `json:"sha256"`
		Content  *string
		Editable bool
	}
	Truncated bool
}

// skillFiles adds a skill's files and the chosen file to its detail view, and
// offers an edit for own skills. A hub without files still shows the skill.
func (p *Fleet) skillFiles(ctx context.Context, v *plugin.View, id, path string, filters skillFilters) {
	var d filesResponse
	var gone string
	var err error
	for {
		q := url.Values{"id": {id}}
		if path != "" {
			q.Set("path", path)
		}
		err = p.get(ctx, "skill-files?"+q.Encode(), p.readToken, &d)
		var failure *hubError
		if errors.As(err, &failure) && failure.status == http.StatusNotFound && path != "" {
			gone, path = path, ""
			continue
		}
		break
	}
	var failure *hubError
	switch {
	case errors.As(err, &failure) && failure.status == http.StatusNotFound:
		v.Blocks = append(v.Blocks, notice("info", "The hub has no files for this skill."))
		return
	case err != nil:
		v.Blocks = append(v.Blocks, notice("warn", "Could not load the skill's files. "+err.Error()))
		return
	case d.Files == nil:
		v.Blocks = append(v.Blocks, notice("info", "The hub has no copy of this skill's files yet."))
		return
	}
	if gone != "" {
		v.Blocks = append(v.Blocks, notice("info", "This skill has no file named "+p.word(gone)+" anymore. Showing SKILL.md."))
	}
	shown := ""
	if d.File != nil {
		shown = d.File.Path
	}
	if files := *d.Files; len(files) > 1 {
		list := plugin.Block{Type: "list", Title: "Files"}
		for _, f := range files {
			it := plugin.Item{Title: p.clean(f.Path, 200), Meta: fileSize(f.Size)}
			if f.Path == shown {
				it.Badges = []plugin.Badge{badge("Showing", "info")}
			} else if skillFile(f.Path) && p.clean(f.Path, 512) == f.Path {
				it.Link = detailLink("skill", "id", id)
				if f.Path != "SKILL.md" {
					it.Link.Params["path"] = f.Path
				}
				for key, values := range filters.values() {
					it.Link.Params[key] = values[0]
				}
			}
			list.Items = append(list.Items, it)
		}
		v.Blocks = append(v.Blocks, list)
		if d.Truncated {
			v.Blocks = append(v.Blocks, notice("info", "The hub listed the first 500 files."))
		}
	}
	f := d.File
	if f == nil {
		return
	}
	title := p.clean(f.Path, 200)
	switch {
	case f.Content == nil && f.Size > maxShown:
		v.Blocks = append(v.Blocks, notice("info", title+" is larger than 256 KiB, so it isn't shown here."))
	case f.Content == nil && f.SHA256 == nil:
		v.Blocks = append(v.Blocks, notice("info", title+" is a symbolic link, so it isn't shown here."))
	case f.Content == nil:
		v.Blocks = append(v.Blocks, notice("info", title+" isn't a text file, so it isn't shown here."))
	default:
		text := p.redact(*f.Content)
		v.Blocks = append(v.Blocks, plugin.Block{Type: "code", Title: title, Text: text})
		// Saving a redacted copy would write the placeholder into the file. A
		// blank file can't be a required field's default.
		if f.Editable && text == *f.Content && strings.TrimSpace(text) != "" && len(text) <= maxEdit && f.SHA256 != nil && fileHash.MatchString(*f.SHA256) && skillFile(f.Path) && !strings.Contains(id, "/") {
			p.offer(v, "edit_skill_file", "Edit "+p.clean(f.Path, 80), "Saving commits the file to the fleet repository. Hosts get the change at their next sync.",
				plugin.Config{"skill": id, "path": f.Path, "sha256": *f.SHA256}, plugin.Config{"content": text})
		}
	}
}
