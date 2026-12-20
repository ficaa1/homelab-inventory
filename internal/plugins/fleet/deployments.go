package fleet

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

var deploymentStates = map[string]plugin.Badge{
	"synced":    badge("Synced", "ok"),
	"updating":  badge("Updating", "info"),
	"available": badge("Update available", "warn"),
	"failed":    badge("Failed", "crit"),
	"offline":   badge("Offline", "muted"),
}

func (data hostsResponse) hasDeployments() bool {
	return slices.ContainsFunc(data.Hosts, func(h hostSummary) bool { return h.DeploymentState != "" })
}

func (h hostSummary) lastSeen(now time.Time) string {
	if h.Seen == nil {
		return "Never reported"
	}
	return "Seen " + age(now, *h.Seen)
}

const readOnly = "Fleet is read-only. Add the operator token in Admin → Plugins to enable actions."

// The hub owns deployment state. A Git revision can change without changing
// this host's snapshot, and a disk warning is independent of sync.
func (p *Fleet) deploymentList(v *plugin.View, data hostsResponse) error {
	if !data.Policy.complete() {
		return errResponse
	}
	p.offer(v, "sync_all", "", "", nil, nil)
	list := plugin.Block{Type: "list", Title: "Hosts"}
	health := plugin.Block{Type: "list", Title: "Disk warnings"}
	offered := len(v.Actions)
	for _, h := range data.Hosts {
		name := p.word(h.Name)
		row := plugin.Item{Title: name, Subtitle: h.lastSeen(data.Generated)}
		if hostID.MatchString(name) && name == h.Name {
			row.Link = detailLink("host", "name", name)
			// Larger fleets can still sync any host from its detail view.
			if h.DeploymentState != "" && offered < 50 {
				row.Action = p.offerAction("sync_host", "", "", plugin.Config{"host": name}, nil)
				if row.Action != nil {
					offered++
				}
			}
		}
		if h.SkillCount != nil {
			row.Subtitle = join(plural(*h.SkillCount, "skill", "skills"), row.Subtitle)
		}
		state := p.enum(h.DeploymentState, deploymentStates)
		if h.DeploymentState == "" {
			state = h.status(data.hostEnvelope)
		}
		row.Badges = []plugin.Badge{state}
		if h.DeploymentState == "updating" {
			v.RefreshSeconds = 5
		}
		list.Items = append(list.Items, row)
		if d := h.Disk.status(data.Policy); d.Text != "" {
			health.Items = append(health.Items, plugin.Item{Title: name, Link: row.Link, Subtitle: h.Disk.label(), Badges: []plugin.Badge{d}})
		}
	}
	v.Blocks = data.hostListNotices()
	if p.operatorToken == "" {
		v.Blocks = append(v.Blocks, notice("info", readOnly))
	}
	v.Blocks = append(v.Blocks, list)
	if len(health.Items) > 0 {
		v.Blocks = append(v.Blocks, health)
	}
	return nil
}

func (p *Fleet) deploymentHost(ctx context.Context, v *plugin.View, data hostResponse, params url.Values) error {
	h, r := data.Host, data.Report
	section := params.Get("section")
	p.offer(v, "sync_host", "", "", plugin.Config{"host": h.Name}, nil)
	if h.DeploymentState == "updating" {
		v.RefreshSeconds = 5
	}
	if p.operatorToken == "" {
		v.Blocks = append(v.Blocks, notice("info", readOnly))
	}
	link := func(section string) *plugin.Link {
		l := detailLink("host", "name", h.Name)
		if section != "" {
			l.Params["section"] = section
		}
		return l
	}
	state := p.enum(h.DeploymentState, deploymentStates)
	status := plugin.Item{Title: state.Text, Tone: state.Tone, Subtitle: h.lastSeen(data.Generated)}
	if section != "" {
		status.Title = join(h.Name, state.Text)
		status.Link = link("")
	}
	if h.DeploymentError != "" {
		v.Blocks = append(v.Blocks, notice("crit", p.clean(h.DeploymentError, 400)))
	}
	if section != "" || r == nil {
		v.Blocks = append(v.Blocks, plugin.Block{Type: "list", Items: []plugin.Item{status}})
	}
	if r == nil {
		v.Blocks = append(v.Blocks, notice("info", "Waiting for the first host report."))
		return nil
	}
	instructions := plugin.Block{Type: "list", Title: "Instruction files", Empty: "No managed instruction files"}
	settings := plugin.Block{Type: "list", Title: "Settings files", Empty: "No managed settings files"}
	if r.ManagedFiles == nil {
		instructions.Empty, settings.Empty = "Instructions not reported", "Settings not reported"
	}
	for _, file := range r.ManagedFiles {
		if !skillFile(file.Path) {
			continue
		}
		state := badge(p.word(file.State), "muted")
		if file.State == "verified" {
			state = badge("Verified", "ok")
		}
		row := plugin.Item{Title: p.clean(file.Path, 512), Subtitle: p.word(file.Harness), Badges: []plugin.Badge{state}}
		switch file.Kind {
		case "instruction":
			instructions.Items = append(instructions.Items, row)
		case "setting":
			settings.Items = append(settings.Items, row)
		}
	}
	switch section {
	case "instructions":
		v.Title = "Instructions"
		v.Blocks = append(v.Blocks, instructions)
		return nil
	case "settings":
		v.Title = "Settings"
		v.Blocks = append(v.Blocks, settings)
		return nil
	case "backups":
		v.Title = "Backups"
		page, _ := strconv.Atoi(params.Get("page"))
		v.Blocks = append(v.Blocks, p.backupList(data, page)...)
		return nil
	case "skills":
		v.Title = "Installed skills"
		return p.installedSkills(ctx, v, h.Name)
	case "details":
		v.Title = "Technical details"
		v.Blocks = append(v.Blocks, p.technicalDetails(data)...)
		return nil
	}

	skills := plugin.Item{Title: "Installed skills", Link: link("skills")}
	if h.SkillCount != nil {
		skills.Meta = strconv.Itoa(*h.SkillCount)
	}
	summary := plugin.Block{Type: "list", Items: []plugin.Item{status, skills}}
	if r.ManagedFiles != nil {
		summary.Items = append(summary.Items,
			plugin.Item{Title: "Instructions", Link: link("instructions"), Meta: strconv.Itoa(len(instructions.Items))},
			plugin.Item{Title: "Settings", Link: link("settings"), Meta: strconv.Itoa(len(settings.Items))})
	}
	backups := plugin.Item{Title: "Backups", Link: link("backups")}
	if r.Backups != nil {
		backups.Meta = strconv.Itoa(len(r.Backups))
	}
	details := plugin.Item{Title: "Technical details", Link: link("details")}
	if h.Counts != nil && h.Counts.Updates > 0 {
		details.Subtitle = plural(h.Counts.Updates, "component update", "component updates")
	}
	if d := h.Disk.status(data.Policy); d.Text != "" {
		details.Badges = []plugin.Badge{d}
		details.Subtitle = h.Disk.label()
	}
	activity := plugin.Block{Type: "list", Title: "Recent activity", Empty: "No activity yet"}
	if r.Activity == nil {
		activity.Empty = "Activity not reported"
	}
	for _, event := range r.Activity {
		activity.Items = append(activity.Items, plugin.Item{Title: p.clean(event.Summary, 400), Subtitle: age(data.Generated, event.At)})
	}
	summary.Items = append(summary.Items, backups, details)
	v.Blocks = append(v.Blocks, summary, activity)
	return nil
}

func (p *Fleet) backupList(data hostResponse, page int) []plugin.Block {
	// Each row can have an action. Keep room for Sync now in the same view.
	const perPage = 40
	count := len(data.Report.Backups)
	last := max(1, (count+perPage-1)/perPage)
	page = min(last, max(1, page))
	var blocks []plugin.Block
	if last > 1 {
		pages := plugin.Block{Type: "filters", Title: "Backup page"}
		start := max(1, min(last-7, page-3))
		for i := start; i <= min(last, start+7); i++ {
			link := detailLink("host", "name", data.Host.Name)
			link.Params["section"], link.Params["page"] = "backups", strconv.Itoa(i)
			pages.Items = append(pages.Items, plugin.Item{Title: strconv.Itoa(i), Link: link, Selected: page == i})
		}
		blocks = append(blocks, pages)
	}
	b := plugin.Block{Type: "list", Title: "Saved files", Empty: "No backups yet"}
	if data.Report.Backups == nil {
		b.Empty = "Backups not reported"
	}
	for _, backup := range data.Report.Backups[(page-1)*perPage : min(count, page*perPage)] {
		item := plugin.Item{Title: p.clean(backup.Path, 400), Subtitle: age(data.Generated, backup.Created)}
		if !backup.Created.IsZero() {
			item.Subtitle = backup.Created.UTC().Format("2 Jan 2006, 15:04:05 UTC")
		}
		if backupID.MatchString(backup.ID) && item.Title != "" {
			confirm := fmt.Sprintf("Restore %s (%s) to a separate folder on %s? Installed files stay unchanged.", p.clean(backup.Path, 140), item.Subtitle, data.Host.Name)
			item.Action = p.offerAction("restore_backup", "", confirm, plugin.Config{"host": data.Host.Name, "backup": backup.ID}, nil)
		}
		b.Items = append(b.Items, item)
	}
	return append(blocks, b)
}

func (p *Fleet) installedSkills(ctx context.Context, v *plugin.View, host string) error {
	var data skillsResponse
	if err := p.get(ctx, "skills", p.readToken, &data); err != nil {
		return err
	}
	list := plugin.Block{Type: "list", Title: "Skills", Empty: "No installed skills"}
	if data.Skills == nil {
		list.Empty = "Skills not reported"
	}
	for _, s := range data.Skills {
		if !slices.ContainsFunc(s.Hosts, func(i installation) bool { return i.Host == host && i.Installed }) {
			continue
		}
		row := plugin.Item{Title: p.word(s.Name), Subtitle: p.label(s.Mode, modes)}
		if skillID.MatchString(s.ID) && p.word(s.ID) == s.ID {
			row.Link = detailLink("skill", "id", s.ID)
		}
		list.Items = append(list.Items, row)
	}
	if data.Truncated {
		v.Blocks = append(v.Blocks, notice("info", "The hub sent a partial skill list."))
	}
	v.Blocks = append(v.Blocks, list)
	return nil
}

func (p *Fleet) technicalDetails(data hostResponse) []plugin.Block {
	h := data.Host
	d := plugin.Item{Title: "Disk", Subtitle: h.Disk.label()}
	if b := h.Disk.status(data.Policy); b.Text != "" {
		d.Badges = []plugin.Badge{b}
	}
	info := plugin.Block{Type: "list", Items: []plugin.Item{d}}
	if h.Version != nil {
		info.Items = append(info.Items, plugin.Item{Title: "Fleet version", Subtitle: p.word(*h.Version)})
	}
	for _, s := range []struct{ label, hash string }{{"Applied snapshot", h.Applied}, {"Desired snapshot", h.Desired}} {
		if fileHash.MatchString(s.hash) {
			info.Items = append(info.Items, plugin.Item{Title: s.label, Subtitle: p.word(s.hash)})
		}
	}
	cost := table("Model-invoked skills", "No context cost reported", col("harness", "Harness"), number("tokens", "Tokens (est.)"), number("skills", "Skills"), number("chars", "Characters"))
	for _, c := range h.Cost {
		cost.Rows = append(cost.Rows, map[string]any{"harness": p.word(c.Harness), "tokens": c.Tokens, "skills": c.Skills, "chars": c.Chars})
	}
	return append([]plugin.Block{info, cost}, p.reportTables(data.Report)...)
}
