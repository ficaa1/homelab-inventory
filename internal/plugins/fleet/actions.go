package fleet

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/fsx"
	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

var skillID = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
var backupID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func field(key, label string, t plugin.FieldType) plugin.Field {
	return plugin.Field{Key: key, Label: label, Type: t, Required: true}
}
func choice(key, label string, options ...plugin.Option) plugin.Field {
	f := field(key, label, plugin.Select)
	f.Options = options
	return f
}
func action(id, label string, destructive bool, fields ...plugin.Field) plugin.ActionSpec {
	return plugin.ActionSpec{ID: id, Label: label, Operator: true, Result: "toast", Destructive: destructive, Fields: fields}
}
func hidden(key, label string) plugin.Field {
	f := field(key, label, plugin.Text)
	f.Hidden = true
	return f
}
func fleetActions() []plugin.ActionSpec {
	source := field("source", "Source", plugin.Text)
	link := field("url", "Link", plugin.URL)
	link.Placeholder = "https://github.com/owner/repo"
	link.Help = "A repository, a folder of skills in one, or a single skill's folder or SKILL.md."
	// Previewing clones the link on the hub and changes nothing, so it
	// returns a view and may take longer than a decision.
	preview := action("preview_source", "Add trial source", false, link)
	preview.Result, preview.Submit, preview.TimeoutSeconds = "view", "Preview", 20
	edit := action("edit_skill_file", "Edit file", false, hidden("skill", "Skill"), hidden("path", "File"), hidden("sha256", "File version"),
		field("content", "Content", plugin.Textarea))
	edit.Submit = "Publish"
	syncHost := action("sync_host", "Sync now", false, hidden("host", "Host"))
	syncAll := action("sync_all", "Sync all", false)
	syncHost.Direct, syncAll.Direct = true, true
	return []plugin.ActionSpec{
		preview,
		syncHost, syncAll,
		action("restore_backup", "Restore copy", true, hidden("host", "Host"), hidden("backup", "Backup")),
		action("add_trial_source", "Start trial", false, field("url", "Link", plugin.URL),
			plugin.Field{Key: "name", Label: "Source name", Type: plugin.Text, Help: "Leave empty to name it after the skill or repository."},
			plugin.Field{Key: "hosts", Label: "Hosts", Type: plugin.Text, Help: "Comma-separated host names. Leave empty for every host."},
			plugin.Field{Key: "model_invoked", Label: "Make skills model-invoked", Type: plugin.Bool}),
		action("set_skill_mode", "Set skill mode", false, field("skill", "Skill", plugin.Text), choice("mode", "Mode", plugin.Option{Value: "model", Label: modes["model"]}, plugin.Option{Value: "user", Label: modes["user"]}, plugin.Option{Value: "exclude", Label: modes["exclude"]})),
		edit,
		action("end_trial", "End trial", true, source, choice("undecided", "Undecided skills", plugin.Option{Value: "user", Label: "User-only"}, plugin.Option{Value: "exclude", Label: "Excluded"}, plugin.Option{Value: "suggestion", Label: "Each skill's suggestion"})),
		action("remove_source", "Remove source", true, source),
		action("commit_checkout", "Commit & sync", false, hidden("host", "Host"), hidden("live_sha256", "Checkout version")),
		action("discard_checkout", "Discard & sync", true, hidden("host", "Host"), hidden("live_sha256", "Checkout version")),
		action("force_file", "Overwrite file", true, field("host", "Host", plugin.Text), field("item", "Item", plugin.Text), field("live_sha256", "Current file hash", plugin.Text)),
	}
}

func (p *Fleet) offer(v *plugin.View, id, label, confirm string, presets, defaults plugin.Config) {
	if len(v.Actions) >= 50 {
		return
	}
	if a := p.offerAction(id, label, confirm, presets, defaults); a != nil {
		v.Actions = append(v.Actions, *a)
	}
}

// Only copy complete, unchanged identifiers into a request. Display text may be shortened.
func (p *Fleet) offerAction(id, label, confirm string, presets, defaults plugin.Config) *plugin.ActionSpec {
	if p.operatorToken == "" {
		return nil
	}
	for _, value := range presets {
		if s, ok := value.(string); ok && (s == "" || s != p.clean(s, 512)) {
			return nil
		}
	}
	for _, a := range p.Manifest().Actions {
		if a.ID != id {
			continue
		}
		if label != "" {
			a.Label = label
		}
		a.Confirm = confirm
		a.Values = presets
		for i, f := range a.Fields {
			if d, ok := defaults[f.Key]; ok {
				a.Fields[i].Default = d
			}
		}
		return &a
	}
	return nil
}

func csv(s string) []string {
	values := []string{}
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			values = append(values, v)
		}
	}
	return values
}
func badField(key, message string) error { return &plugin.FieldError{Key: key, Message: message} }

// The hub edits files up to 100 KiB.
const maxEdit = 100 << 10

var fileHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// skillFile accepts a relative path inside a skill, as the hub lists them.
func skillFile(s string) bool {
	return s != "" && len(s) <= 512 && filepath.IsLocal(s) && !strings.ContainsAny(s, "\\\x00")
}

// sourceLink keeps the parts of a pasted link the hub resolves. Links copied
// from GitHub often carry ?tab=… or #readme, which select nothing.
func sourceLink(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", badField("url", "Use an https:// link without a user name or password.")
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	link := u.String()
	if len(link) > 512 {
		return "", badField("url", "Use a link of up to 512 characters.")
	}
	return link, nil
}
func actionParams(id string, in plugin.Config) (plugin.Config, error) {
	params := maps.Clone(in)
	get := func(k string) string { v, _ := params[k].(string); return v }
	switch id {
	case "sync_all":
		return plugin.Config{}, nil
	case "sync_host", "restore_backup":
		if !hostID.MatchString(get("host")) {
			return nil, badField("host", "Choose a host from Hosts.")
		}
		if id == "restore_backup" && !backupID.MatchString(get("backup")) {
			return nil, badField("backup", "Choose a backup from the host.")
		}
	case "preview_source", "add_trial_source":
		link, err := sourceLink(get("url"))
		if err != nil {
			return nil, err
		}
		params["url"] = link
		if id == "preview_source" {
			break
		}
		if name := strings.TrimSpace(get("name")); name == "" {
			delete(params, "name")
		} else if !sourceID.MatchString(name) {
			return nil, badField("name", "Use 1–64 lowercase letters, digits, dots, underscores or hyphens. Start with a letter or digit.")
		} else {
			params["name"] = name
		}
		hosts := csv(get("hosts"))
		for _, h := range hosts {
			if !hostID.MatchString(h) {
				return nil, badField("hosts", "Use host names of up to 32 lowercase letters, digits or hyphens, starting with a letter.")
			}
		}
		params["hosts"] = nil
		if len(hosts) > 0 {
			params["hosts"] = hosts
		}
		if _, ok := params["model_invoked"]; !ok {
			params["model_invoked"] = false
		}
	case "edit_skill_file":
		if !skillID.MatchString(get("skill")) || !skillFile(get("path")) || !fileHash.MatchString(get("sha256")) {
			return nil, errors.New("Open the file again from its skill, then edit it.")
		}
		if len(get("content")) > maxEdit {
			return nil, badField("content", "Keep the file under 100 KiB.")
		}
	case "end_trial", "remove_source":
		if !sourceID.MatchString(get("source")) {
			return nil, badField("source", "Choose a valid source from Skills or Trials.")
		}
	case "set_skill_mode":
		if !skillID.MatchString(get("skill")) {
			return nil, badField("skill", "Choose a skill from Skills.")
		}
	case "commit_checkout", "discard_checkout":
		if !hostID.MatchString(get("host")) || !fileHash.MatchString(get("live_sha256")) {
			return nil, errors.New("Reopen the host and review its latest changes.")
		}
	case "force_file":
		if !hostID.MatchString(get("host")) {
			return nil, badField("host", "Choose a host from Hosts.")
		}
		if len([]rune(get("item"))) > 512 || get("item") == "" {
			return nil, badField("item", "Choose a file from the host's attention list.")
		}
	case "proxy_set_strategy":
		// The registry checks the strategy option and requires the opaque etag.
	case "proxy_set_account_routing", "proxy_set_account_enabled", "proxy_refresh_account", "proxy_reset_cooldown", "proxy_reauth_start":
		if !proxyID.MatchString(get("account")) {
			return nil, badField("account", "Choose an account from Proxy.")
		}
		if id == "proxy_set_account_routing" {
			priority, ok := params["priority"].(float64)
			if !ok || priority != math.Trunc(priority) {
				return nil, badField("priority", "Enter a whole number for priority.")
			}
			weight, ok := params["weight"].(float64)
			if !ok || weight < 0 || weight > 1000000 {
				return nil, badField("weight", "Enter a weight from 0 to 1000000.")
			}
		}
	case "proxy_reauth_finish":
		if !proxyID.MatchString(get("session")) {
			return nil, badField("session", "Open the sign-in session from your account.")
		}
	default:
		return nil, plugin.ErrNotFound
	}
	return params, nil
}

type pendingReceipt struct {
	Key     string    `json:"key"`
	Created time.Time `json:"created_at"`
}

func (p *Fleet) reserve(id string, params plugin.Config) (path, key string, err error) {
	canonical, err := json.Marshal(params)
	if err != nil {
		return "", "", err
	}
	hash := hmac.New(sha256.New, []byte(p.operatorToken))
	hash.Write([]byte(p.base + "\x00" + id + "\x00"))
	hash.Write(canonical)
	dir := filepath.Join(p.host.CacheDir(), "receipts")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	path = filepath.Join(dir, hex.EncodeToString(hash.Sum(nil)))
	data, err := os.ReadFile(path)
	now := p.host.Now()
	if err == nil {
		var saved pendingReceipt
		if json.Unmarshal(data, &saved) != nil || saved.Created.IsZero() || saved.Key == "" {
			return "", "", errors.New("Cannot read the pending fleet receipt.")
		}
		if now.Sub(saved.Created) < 30*24*time.Hour {
			return path, saved.Key, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	var random [16]byte
	rand.Read(random[:])
	key = hex.EncodeToString(random[:])
	data, err = json.Marshal(pendingReceipt{key, now})
	if err != nil {
		return "", "", err
	}
	return path, key, fsx.WriteAtomic(path, data, 0600)
}

type receiptResponse struct {
	envelope
	Receipt *struct {
		Reauth                             *reauthReceipt
		ID, Action, Summary, Commit, State string
		Hosts                              []struct{ Host, State string }
		Force                              *struct{ State string }
		Error                              *hubProblem
	}
}

func (e *hubError) actionValidationError() bool {
	if e.status/100 != 4 {
		return false
	}
	switch e.code {
	case "bad_request", "not_found", "conflict", "not_editable",
		"idempotency_mismatch", "too_large", "invalid_param":
		return true
	}
	return false
}

func (r receiptResponse) valid(action string) bool {
	if r.Receipt == nil || strings.TrimSpace(r.Receipt.ID) == "" || r.Receipt.Action != action {
		return false
	}
	switch r.Receipt.State {
	case "failed":
		return r.Receipt.Error != nil && r.Receipt.Error.Code != ""
	case "done", "working":
		return strings.TrimSpace(r.Receipt.Summary) != ""
	}
	return false
}

func releaseReceipt(path string) error {
	if err := os.Remove(path); err != nil {
		return errors.New("The hub answered. Check the current state and the fleet plugin cache permissions.")
	}
	return nil
}

func (p *Fleet) Action(ctx context.Context, id string, in plugin.Config) (plugin.View, error) {
	var v plugin.View
	if p.operatorToken == "" || p.base == "" {
		return v, errors.New("Set the hub URL and operator token in Admin → Plugins.")
	}
	params, err := actionParams(id, in)
	if err != nil {
		return v, err
	}
	if id == "preview_source" {
		return p.previewSource(ctx, params["url"].(string))
	}
	var accountLabel string
	if id == "proxy_reauth_start" {
		account := params["account"].(string)
		var d proxyResponse
		if err := p.get(ctx, "proxy/accounts/"+account, p.readToken, &d); err != nil {
			return v, err
		}
		if d.Account == nil || d.Account.ID != account {
			return v, errResponse
		}
		accountLabel = p.word(d.Account.Label)
	}
	// No HTML escaping: it would grow a file edit full of angle brackets past
	// the hub's request limit.
	var payload bytes.Buffer
	enc := json.NewEncoder(&payload)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"params": params}); err != nil {
		return v, errResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/v1/actions/"+id, &payload)
	if err != nil {
		return v, errResponse
	}
	// A transport retry would bypass the user's decision to reconcile the receipt.
	req.GetBody = nil
	path, key, err := p.reserve(id, params)
	if err != nil {
		return v, errors.New("Could not save the receipt. Check the fleet plugin cache permissions and free space.")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.operatorToken)
	req.Header.Set("Idempotency-Key", key)
	resp, err := plugin.WithoutRedirects(p.host.HTTP()).Do(req)
	if err != nil {
		return v, errors.New("Fleet hub unavailable. Check the hub, then retry to reconcile this change.")
	}
	defer resp.Body.Close()
	// A timeout can arrive after the headers. Keep the key until the full reply has arrived.
	const maxReply = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return v, errors.New("The hub reply was interrupted. Check the hub, then retry to reconcile this change.")
	}
	if len(body) > maxReply {
		return v, errResponse
	}
	reply := &http.Response{StatusCode: resp.StatusCode, Body: io.NopCloser(bytes.NewReader(body))}
	var response receiptResponse
	finish := id == "proxy_reauth_finish"
	if err = p.decode(reply, p.operatorToken, &response, finish); err != nil {
		var failure *hubError
		if errors.As(err, &failure) {
			if failure.actionValidationError() {
				if removeErr := releaseReceipt(path); removeErr != nil {
					return v, removeErr
				}
			}
			if finish {
				if failure.status == http.StatusUnprocessableEntity && failure.field == "redirect_url" {
					return v, badField("redirect_url", redirectAddressHelp)
				}
			} else if failure.status/100 == 4 && failure.field != "" {
				return v, badField(failure.field, failure.message)
			}
		}
		return v, err
	}
	if !response.valid(id) {
		return v, errResponse
	}
	r := response.Receipt
	if id == "proxy_reauth_start" && r.State == "done" {
		v, err = p.signInStarted(response, accountLabel)
		if err != nil {
			return v, err
		}
	}
	if r.State != "working" {
		if err = releaseReceipt(path); err != nil {
			return plugin.View{}, err
		}
	}
	if r.State == "failed" {
		if finish {
			if r.Error.Code == "invalid_param" && r.Error.Field == "redirect_url" {
				return v, badField("redirect_url", redirectAddressHelp)
			}
			return v, errors.New(signInError(r.Error.Code))
		}
		if r.Error.Message != "" {
			return v, errors.New(p.clean(r.Error.Message, 400))
		}
		return v, errors.New("The hub could not apply the change.")
	}
	if id == "proxy_reauth_start" && r.State == "done" {
		return v, nil
	}
	v = plugin.View{UpdatedAt: response.Generated}
	if finish {
		v.Title, _ = signInCopy("ok")
	} else if id == "proxy_reauth_start" {
		v.Title = "Starting sign-in."
	} else {
		v.Title = p.clean(r.Summary, 400)
	}
	if r.State == "working" {
		if finish {
			v.Title, _ = signInCopy("working")
		}
		v.Title = "Working: " + v.Title
		v.Blocks = []plugin.Block{notice("info", "Still working. The result shows here when it lands.")}
		return v, nil
	}
	if finish {
		return v, nil
	}
	detail := "Applied"
	var pending []string
	for _, h := range r.Hosts {
		if h.State == "pending" {
			pending = append(pending, p.word(h.Host))
		}
	}
	if len(pending) > 0 {
		detail = "Pending on " + strings.Join(pending, ", ")
	}
	if r.Commit != "" {
		runes := []rune(p.word(r.Commit))
		detail = join(detail, "Commit "+string(runes[:min(7, len(runes))]))
	}
	if id == "force_file" && r.Force != nil {
		detail = join(detail, p.enum(r.Force.State, forceStates).Text)
	}
	v.Blocks = []plugin.Block{notice("info", detail)}
	return v, nil
}
