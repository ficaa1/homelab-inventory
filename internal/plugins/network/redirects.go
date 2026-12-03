package network

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

const (
	maxMapFileBytes     = 1 << 20 // 1 MiB cap for domains.map reads
	maxAppliedFileBytes = 256     // SHA-256 hex receipt written by gateway reloader
	mapFileBaseName     = "domains.map"
	appliedFileBaseName = "domains.map.applied"
)

type redirectGateway struct {
	ID      string
	Name    string
	IP      string
	MapFile string
}

type storedRedirect struct {
	Domain      string    `json:"domain"`
	GatewayIP   string    `json:"gatewayIp"`
	Group       string    `json:"group,omitempty"`
	Enabled     bool      `json:"enabled"`
	PendingSync bool      `json:"pendingSync,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type storedRedirectFile struct {
	Redirects []storedRedirect `json:"redirects"`
}

type adguardRewrite struct {
	Domain  string `json:"domain"`
	Answer  string `json:"answer"`
	Enabled *bool  `json:"enabled,omitempty"`
}

func (r adguardRewrite) isEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

type redirectGatewayView struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	IP            string `json:"ip"`
	MapConfigured bool   `json:"mapConfigured"`
	MapStatus     string `json:"mapStatus"` // "synced", "pending", "drift", "unavailable", "not configured"
	MapError      string `json:"mapError,omitempty"`
	ActiveCount   int    `json:"activeCount"`
	PausedCount   int    `json:"pausedCount"`
	DriftCount    int    `json:"driftCount"`
}

type redirectRuleView struct {
	Domain      string `json:"domain"`
	GatewayIP   string `json:"gatewayIp"`
	GatewayName string `json:"gatewayName"`
	Group       string `json:"group"`
	Enabled     bool   `json:"enabled"`
	InAdguard   bool   `json:"inAdguard"`
	InAllowlist *bool  `json:"inAllowlist"`
	Status      string `json:"status"` // "active", "paused", "drift", "conflict"
	DriftReason string `json:"driftReason,omitempty"`
	PendingSync bool   `json:"pendingSync,omitempty"`
}

type redirectCounts struct {
	Status     string `json:"status"`
	Configured bool   `json:"configured"`
	Active     int    `json:"active"`
	Paused     int    `json:"paused"`
	Drift      int    `json:"drift"`
	Gateways   int    `json:"gateways"`
}

type redirectsAnswer struct {
	Status                  string                `json:"status"` // "ok", "not configured", "unavailable", "partial"
	Configured              bool                  `json:"configured"`
	AdguardStatus           string                `json:"adguardStatus"` // "ok", "not configured", "unavailable"
	AdguardRewritesDisabled bool                  `json:"adguardRewritesDisabled,omitempty"`
	Message                 string                `json:"message,omitempty"`
	Diagnostics             []string              `json:"diagnostics,omitempty"`
	GeneratedAt             time.Time             `json:"generatedAt"`
	Gateways                []redirectGatewayView `json:"gateways"`
	Redirects               []redirectRuleView    `json:"redirects"`
	ActiveCount             int                   `json:"activeCount"`
	PausedCount             int                   `json:"pausedCount"`
	DriftCount              int                   `json:"driftCount"`
}

func parseRedirectGateways(raw string) ([]redirectGateway, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' })
	out := make([]redirectGateway, 0, len(parts))
	seenIP := map[string]bool{}
	seenName := map[string]bool{}
	seenMap := map[string]bool{}
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 || eq == len(entry)-1 {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Use Name=IP or Name=IP:/path/to/domains.map entries separated by commas"}
		}
		name := strings.TrimSpace(entry[:eq])
		rest := strings.TrimSpace(entry[eq+1:])
		if len(name) == 0 || len(name) > 40 || strings.ContainsAny(name, "=:<>\"\r\n\t") {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Gateway name must be 1–40 plain characters without =, :, quotes or brackets"}
		}
		ipStr, mapFile := rest, ""
		if colon := strings.IndexByte(rest, ':'); colon >= 0 {
			ipStr = strings.TrimSpace(rest[:colon])
			mapFile = strings.TrimSpace(rest[colon+1:])
		}
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.To4() == nil {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Use a valid IPv4 address for each gateway (for example RegionA=192.0.2.20)"}
		}
		ipNorm := ip.To4().String()
		if seenIP[ipNorm] {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Each redirect gateway must use a distinct IPv4 address"}
		}
		if seenName[strings.ToLower(name)] {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Each redirect gateway must use a distinct name"}
		}
		if mapFile != "" {
			if err := validateMapPath(mapFile); err != nil {
				return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: err.Error()}
			}
			if seenMap[mapFile] {
				return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Each redirect gateway must use a distinct domains.map path"}
			}
			seenMap[mapFile] = true
		}
		seenIP[ipNorm] = true
		seenName[strings.ToLower(name)] = true
		id := strings.ToLower(strings.ReplaceAll(name, " ", "-"))
		out = append(out, redirectGateway{ID: id, Name: name, IP: ipNorm, MapFile: mapFile})
	}
	return out, nil
}

// validateMapPath enforces a dedicated filename (domains.map) at a clean
// absolute path so arbitrary configuration files cannot be targeted.
func validateMapPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\r\n\t\x00") {
		return errors.New("Allowlist path must be an absolute path ending in /domains.map")
	}
	if filepath.Clean(p) != p || strings.Contains(p, "..") {
		return errors.New("Allowlist path must be a clean absolute path without '..'")
	}
	if filepath.Base(p) != mapFileBaseName {
		return errors.New("Allowlist filename must be exactly domains.map")
	}
	if filepath.Dir(p) == "/" {
		return errors.New("Place domains.map inside a dedicated directory")
	}
	return nil
}

func validateRedirectDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return "", errors.New("Enter at least one domain such as example.com or *.example.com")
	}
	if strings.Contains(d, "://") || strings.ContainsAny(d, "/?#: \t\r\n;\"'\\") {
		return "", errors.New("Use a domain like example.com or *.example.com (no https://, port or path)")
	}
	wild := false
	check := d
	if strings.HasPrefix(check, "*.") {
		wild = true
		check = check[2:]
	}
	if strings.Contains(check, "*") {
		return "", errors.New("Wildcards are only allowed at the start as *.example.com")
	}
	if len(check) > 253 || !strings.Contains(check, ".") || strings.HasPrefix(check, ".") || strings.HasSuffix(check, ".") {
		return "", errors.New("Use a domain like example.com or *.example.com")
	}
	labels := strings.Split(check, ".")
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return "", errors.New("Use letters, digits and hyphens in domain labels")
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", errors.New("Use letters, digits and hyphens in domain labels")
			}
		}
	}
	if wild {
		return "*." + check, nil
	}
	return check, nil
}

func cleanRedirectGroup(raw string) (string, error) {
	g := strings.TrimSpace(raw)
	if len([]rune(g)) > 64 {
		return "", errors.New("Keep site group names to 64 characters or fewer")
	}
	if strings.ContainsAny(g, "\r\n<>") {
		return "", errors.New("Site group name must not contain line breaks or angle brackets")
	}
	return g, nil
}

// ------------------------------------------------------------ local state store

func (n *Network) redirectStorePath() string {
	dir := n.host.CacheDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "vpn-redirects.json")
}

func (n *Network) loadStoredRedirects() ([]storedRedirect, int, error) {
	p := n.redirectStorePath()
	if p == "" {
		return []storedRedirect{}, 0, nil
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return []storedRedirect{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var sf storedRedirectFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, 0, err
	}
	out := make([]storedRedirect, 0, len(sf.Redirects))
	skipped := 0
	for _, s := range sf.Redirects {
		dom, derr := validateRedirectDomain(s.Domain)
		ip := net.ParseIP(strings.TrimSpace(s.GatewayIP))
		grp, gerr := cleanRedirectGroup(s.Group)
		if derr != nil || ip == nil || ip.To4() == nil || gerr != nil {
			skipped++
			continue
		}
		s.Domain = dom
		s.GatewayIP = ip.To4().String()
		s.Group = grp
		out = append(out, s)
	}
	return out, skipped, nil
}

func (n *Network) saveStoredRedirects(list []storedRedirect) error {
	p := n.redirectStorePath()
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	clean := make([]storedRedirect, 0, len(list))
	for _, s := range list {
		dom, err := validateRedirectDomain(s.Domain)
		if err != nil {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(s.GatewayIP))
		if ip == nil || ip.To4() == nil {
			continue
		}
		grp, err := cleanRedirectGroup(s.Group)
		if err != nil {
			grp = ""
		}
		s.Domain = dom
		s.GatewayIP = ip.To4().String()
		s.Group = grp
		clean = append(clean, s)
	}
	sort.Slice(clean, func(i, j int) bool {
		if clean[i].GatewayIP != clean[j].GatewayIP {
			return clean[i].GatewayIP < clean[j].GatewayIP
		}
		return clean[i].Domain < clean[j].Domain
	})
	b, err := json.MarshalIndent(storedRedirectFile{Redirects: clean}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicSynced(filepath.Dir(p), filepath.Base(p), append(b, '\n'), 0o600)
}

// ------------------------------------------------------------ symlink-safe anchored file helpers

func checkNoSymlinkAncestors(dir string) error {
	clean := filepath.Clean(dir)
	if !strings.HasPrefix(clean, "/") {
		return errors.New("directory must be absolute")
	}
	cur := "/"
	for _, part := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlink component in allowlist path is not permitted")
		}
		if !fi.IsDir() {
			return errors.New("allowlist parent is not a directory")
		}
	}
	return nil
}

func openTrustedMapDir(mapPath string) (*os.Root, string, error) {
	if err := validateMapPath(mapPath); err != nil {
		return nil, "", err
	}
	dir := filepath.Dir(mapPath)
	if err := checkNoSymlinkAncestors(dir); err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	return root, dir, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func writeFileAtomicSynced(dir, base string, data []byte, perm os.FileMode) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if fi, err := root.Lstat(base); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errors.New("target file must be a regular non-symlink file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmpName := ".tmp-" + base + "-" + randomHex(8)
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpName)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpName, base); err != nil {
		return err
	}
	cleanup = false
	return syncDir(dir)
}

// ------------------------------------------------------------ AdGuard Home HTTP API

func (n *Network) adguardReq(ctx context.Context, method, path string, payload any, out any) (int, error) {
	base := n.extraText("adguard_url")
	if base == "" {
		return 0, errors.New("AdGuard Home URL is not configured")
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return 0, errors.New("invalid AdGuard request")
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	user := n.extraText("adguard_user")
	pass := n.extraText("adguard_password")
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := plugin.WithoutRedirects(n.host.HTTP()).Do(req)
	if err != nil {
		return 0, errors.New("AdGuard Home is unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, errors.New("AdGuard Home rejected the configured credentials")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("AdGuard Home refused the request (HTTP %d)", resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, plugin.MaxHTTPBody)).Decode(out); err != nil {
			return resp.StatusCode, errors.New("invalid AdGuard Home response")
		}
	}
	return resp.StatusCode, nil
}

func (n *Network) adguardRewrites(ctx context.Context) ([]adguardRewrite, error) {
	var list []adguardRewrite
	if _, err := n.adguardReq(ctx, http.MethodGet, "/control/rewrite/list", nil, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// adguardRewritesEnabled queries AdGuard Home's global rewrite toggle when
// supported. Older versions return 404, which is treated as unknown (nil).
func (n *Network) adguardRewritesEnabled(ctx context.Context) *bool {
	var st struct {
		Enabled *bool `json:"enabled"`
	}
	status, err := n.adguardReq(ctx, http.MethodGet, "/control/rewrite/settings", nil, &st)
	if err != nil || status != http.StatusOK {
		return nil
	}
	return st.Enabled
}

func (n *Network) adguardAdd(ctx context.Context, domain, answer string) error {
	en := true
	_, err := n.adguardReq(ctx, http.MethodPost, "/control/rewrite/add", adguardRewrite{Domain: domain, Answer: answer, Enabled: &en}, nil)
	return err
}

func (n *Network) adguardDelete(ctx context.Context, rw adguardRewrite) error {
	_, err := n.adguardReq(ctx, http.MethodPost, "/control/rewrite/delete", rw, nil)
	return err
}

func (n *Network) adguardStatus(ctx context.Context) (string, error) {
	var st struct {
		Version string `json:"version"`
		Running bool   `json:"running"`
	}
	if _, err := n.adguardReq(ctx, http.MethodGet, "/control/status", nil, &st); err != nil {
		return "", err
	}
	if st.Version != "" {
		return "Version " + n.text(st.Version), nil
	}
	return "Connected", nil
}

// ------------------------------------------------------------ domains.map file helpers

type mapReadResult struct {
	domains map[string]bool
	applied bool // true only when sibling domains.map.applied matches the file's SHA-256
}

func readBoundedRegularFile(root *os.Root, name string, limit int64) ([]byte, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, errors.New("allowlist must be a regular non-symlink file")
	}
	if fi.Size() > limit {
		return nil, errors.New("allowlist file exceeds size limit")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("allowlist file exceeds size limit")
	}
	return b, nil
}

// readMapDomains strictly parses exact `<domain> 1;` lines (stripping `#`
// comments anywhere on a line) and rejects unsupported nginx map syntax such
// as leading-dot `.example.com` entries so we never misread the allowlist.
func readMapDomains(path string) (mapReadResult, error) {
	root, _, err := openTrustedMapDir(path)
	if err != nil {
		return mapReadResult{}, err
	}
	defer root.Close()

	b, err := readBoundedRegularFile(root, mapFileBaseName, maxMapFileBytes)
	if err != nil {
		return mapReadResult{}, err
	}
	set := map[string]bool{}
	for _, raw := range strings.Split(string(b), "\n") {
		if idx := strings.IndexByte(raw, '#'); idx >= 0 {
			raw = raw[:idx]
		}
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if !strings.HasSuffix(line, ";") {
			return mapReadResult{}, errors.New("Unsupported syntax in allowlist file")
		}
		line = strings.TrimSpace(strings.TrimSuffix(line, ";"))
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != "1" {
			return mapReadResult{}, errors.New("Unsupported syntax in allowlist file")
		}
		// Reject leading-dot nginx suffix syntax (.example.com) explicitly.
		if strings.HasPrefix(fields[0], ".") {
			return mapReadResult{}, errors.New("Unsupported leading-dot entry in allowlist file; use *.example.com")
		}
		dom, verr := validateRedirectDomain(fields[0])
		if verr != nil {
			return mapReadResult{}, errors.New("Invalid domain entry in allowlist file")
		}
		set[dom] = true
	}

	sum := sha256.Sum256(b)
	wantHash := hex.EncodeToString(sum[:])
	applied := false
	if ab, aerr := readBoundedRegularFile(root, appliedFileBaseName, maxAppliedFileBytes); aerr == nil {
		if strings.EqualFold(strings.TrimSpace(string(ab)), wantHash) {
			applied = true
		}
	}
	return mapReadResult{domains: set, applied: applied}, nil
}

func writeMapDomains(path string, domains []string) error {
	root, dir, err := openTrustedMapDir(path)
	if err != nil {
		return err
	}
	root.Close()

	uniq := map[string]bool{}
	sorted := make([]string, 0, len(domains))
	for _, raw := range domains {
		norm, verr := validateRedirectDomain(raw)
		if verr != nil {
			return errors.New("Refused to write invalid domain to allowlist file")
		}
		if uniq[norm] {
			continue
		}
		uniq[norm] = true
		sorted = append(sorted, norm)
	}
	sort.Strings(sorted)
	var buf bytes.Buffer
	buf.WriteString("# Managed by homelab-inventory.\n")
	buf.WriteString("# Exact hostnames (example.com) and subdomain wildcards (*.example.com).\n")
	for _, d := range sorted {
		buf.WriteString(d)
		buf.WriteString(" 1;\n")
	}
	return writeFileAtomicSynced(dir, mapFileBaseName, buf.Bytes(), 0o644)
}

// ------------------------------------------------------------ AdGuard indexing helpers

type agIndex struct {
	byDomain map[string][]adguardRewrite
	invalid  int
}

func indexAdguardRewrites(list []adguardRewrite) agIndex {
	idx := agIndex{byDomain: map[string][]adguardRewrite{}}
	for _, rw := range list {
		dom, err := validateRedirectDomain(rw.Domain)
		if err != nil {
			idx.invalid++
			continue
		}
		idx.byDomain[dom] = append(idx.byDomain[dom], rw)
	}
	return idx
}

func (idx agIndex) classify(domain, gwIP string) (enabledMatch bool, disabledMatch bool, conflict bool, matching []adguardRewrite) {
	for _, rw := range idx.byDomain[domain] {
		ans := strings.TrimSpace(rw.Answer)
		if ans == gwIP {
			matching = append(matching, rw)
			if rw.isEnabled() {
				enabledMatch = true
			} else {
				disabledMatch = true
			}
		} else if rw.isEnabled() {
			conflict = true
		}
	}
	return
}

// ------------------------------------------------------------ state & queries

func (n *Network) gatewayByIP(ip string) (redirectGateway, bool) {
	for _, gw := range n.redirectGateways {
		if gw.IP == ip {
			return gw, true
		}
	}
	return redirectGateway{}, false
}

func (n *Network) redirectsAnswer(ctx context.Context) redirectsAnswer {
	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	return n.redirectsLocked(ctx)
}

func (n *Network) redirectsLocked(ctx context.Context) redirectsAnswer {
	now := n.host.Now().UTC()
	out := redirectsAnswer{
		Status:        "not configured",
		AdguardStatus: "not configured",
		GeneratedAt:   now,
		Gateways:      []redirectGatewayView{},
		Redirects:     []redirectRuleView{},
	}
	adguardURL := n.extraText("adguard_url")
	if adguardURL == "" || len(n.redirectGateways) == 0 {
		if adguardURL == "" && len(n.redirectGateways) == 0 {
			out.Message = "Configure AdGuard Home and at least one redirect gateway in Admin → Plugins → Network."
		} else if adguardURL == "" {
			out.Message = "Set the AdGuard Home URL in Admin → Plugins → Network."
		} else {
			out.Message = "Add at least one redirect gateway (Name=IP) in Admin → Plugins → Network."
		}
		return out
	}
	out.Configured = true

	stored, invalidStored, err := n.loadStoredRedirects()
	if err != nil {
		stored = []storedRedirect{}
		out.Diagnostics = append(out.Diagnostics, "Saved redirect metadata could not be read.")
	} else if invalidStored > 0 {
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Skipped %d invalid saved redirect entries.", invalidStored))
	}
	storedByKey := map[string]storedRedirect{}
	for _, s := range stored {
		storedByKey[s.Domain+"|"+s.GatewayIP] = s
	}

	gwByIP := map[string]redirectGateway{}
	mapRes := map[string]mapReadResult{}
	mapErrs := map[string]string{}
	for _, gw := range n.redirectGateways {
		gwByIP[gw.IP] = gw
		if gw.MapFile != "" {
			mr, merr := readMapDomains(gw.MapFile)
			if merr != nil {
				mapErrs[gw.IP] = merr.Error()
			} else {
				mapRes[gw.IP] = mr
			}
		}
	}

	rewrites, agErr := n.adguardRewrites(ctx)
	var agIdx agIndex
	if agErr != nil {
		out.AdguardStatus = "unavailable"
		out.Status = "unavailable"
		out.Message = agErr.Error()
	} else {
		out.AdguardStatus = "ok"
		out.Status = "ok"
		if globalEn := n.adguardRewritesEnabled(ctx); globalEn != nil && !*globalEn {
			out.AdguardRewritesDisabled = true
			out.Diagnostics = append(out.Diagnostics, "AdGuard Home DNS rewrites are globally disabled.")
		}
		agIdx = indexAdguardRewrites(rewrites)
		if agIdx.invalid > 0 {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Skipped %d AdGuard rewrite entries with invalid hostnames.", agIdx.invalid))
		}
		for dom, entries := range agIdx.byDomain {
			for _, rw := range entries {
				ip := strings.TrimSpace(rw.Answer)
				if _, ok := gwByIP[ip]; !ok {
					continue
				}
				key := dom + "|" + ip
				if _, exists := storedByKey[key]; !exists {
					storedByKey[key] = storedRedirect{
						Domain:    dom,
						GatewayIP: ip,
						Enabled:   rw.isEnabled(),
					}
				}
			}
		}
	}

	gwViews := make([]redirectGatewayView, 0, len(n.redirectGateways))
	gwIndex := map[string]int{}
	for i, gw := range n.redirectGateways {
		ms := "not configured"
		me := ""
		if gw.MapFile != "" {
			if e, bad := mapErrs[gw.IP]; bad {
				ms = "unavailable"
				me = e
			} else if mapRes[gw.IP].applied {
				ms = "synced"
			} else {
				ms = "pending"
			}
		}
		gwViews = append(gwViews, redirectGatewayView{
			ID:            gw.ID,
			Name:          n.text(gw.Name),
			IP:            gw.IP,
			MapConfigured: gw.MapFile != "",
			MapStatus:     ms,
			MapError:      me,
		})
		gwIndex[gw.IP] = i
	}

	keys := make([]string, 0, len(storedByKey))
	for k := range storedByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	rules := make([]redirectRuleView, 0, len(keys))
	knownMapDomains := map[string]map[string]bool{}
	for _, k := range keys {
		sr := storedByKey[k]
		gw, ok := gwByIP[sr.GatewayIP]
		if !ok {
			continue
		}
		if knownMapDomains[gw.IP] == nil {
			knownMapDomains[gw.IP] = map[string]bool{}
		}
		knownMapDomains[gw.IP][sr.Domain] = true

		enAG, disAG, conflict := false, false, false
		if out.AdguardStatus == "ok" {
			enAG, disAG, conflict, _ = agIdx.classify(sr.Domain, gw.IP)
		}

		var inMap *bool
		mapDrift := false
		mapReason := ""
		if gw.MapFile != "" && mapErrs[gw.IP] == "" {
			present := mapRes[gw.IP].domains[sr.Domain]
			inMap = &present
			if sr.Enabled && !present {
				mapDrift = true
				mapReason = "Missing from allowlist"
			} else if !sr.Enabled && present {
				mapDrift = true
				mapReason = "Still present in allowlist"
			}
		}

		reasons := []string{}
		if sr.PendingSync {
			reasons = append(reasons, "Pending sync")
		}
		agDrift := false
		if out.AdguardStatus == "ok" {
			if sr.Enabled && !enAG {
				agDrift = true
				if disAG {
					reasons = append(reasons, "Disabled in AdGuard")
				} else {
					reasons = append(reasons, "Missing from AdGuard")
				}
			} else if !sr.Enabled && enAG {
				agDrift = true
				reasons = append(reasons, "Still active in AdGuard")
			}
		}
		if mapDrift && mapReason != "" {
			reasons = append(reasons, mapReason)
		}
		if conflict {
			reasons = append(reasons, "Conflicting AdGuard rewrite points to another target")
		}

		status := "paused"
		if sr.Enabled {
			status = "active"
		}
		if conflict {
			status = "conflict"
		} else if agDrift || mapDrift || sr.PendingSync {
			status = "drift"
		}

		idx := gwIndex[gw.IP]
		switch status {
		case "active":
			gwViews[idx].ActiveCount++
			out.ActiveCount++
		case "paused":
			gwViews[idx].PausedCount++
			out.PausedCount++
		case "drift", "conflict":
			gwViews[idx].DriftCount++
			out.DriftCount++
			if mapDrift && (gwViews[idx].MapStatus == "synced" || gwViews[idx].MapStatus == "pending") {
				gwViews[idx].MapStatus = "drift"
			}
		}
		rules = append(rules, redirectRuleView{
			Domain:      n.text(sr.Domain),
			GatewayIP:   gw.IP,
			GatewayName: n.text(gw.Name),
			Group:       n.text(sr.Group),
			Enabled:     sr.Enabled,
			InAdguard:   enAG,
			InAllowlist: inMap,
			Status:      status,
			DriftReason: strings.Join(reasons, " · "),
			PendingSync: sr.PendingSync,
		})
	}

	// Flag untracked domains sitting in domains.map (paused rules already accounted for above).
	for i, gw := range n.redirectGateways {
		if gw.MapFile == "" || mapErrs[gw.IP] != "" {
			continue
		}
		extra := 0
		for dom := range mapRes[gw.IP].domains {
			if !knownMapDomains[gw.IP][dom] {
				extra++
			}
		}
		if extra > 0 {
			gwViews[i].MapStatus = "drift"
			gwViews[i].DriftCount += extra
			out.DriftCount += extra
		}
	}

	if out.Status == "ok" {
		for _, g := range gwViews {
			if g.MapStatus == "unavailable" {
				out.Status = "partial"
				break
			}
		}
	}

	sort.Slice(rules, func(i, j int) bool {
		gi, gj := strings.ToLower(rules[i].Group), strings.ToLower(rules[j].Group)
		if gi != gj {
			if gi == "" {
				return false
			}
			if gj == "" {
				return true
			}
			return gi < gj
		}
		if rules[i].GatewayName != rules[j].GatewayName {
			return rules[i].GatewayName < rules[j].GatewayName
		}
		return rules[i].Domain < rules[j].Domain
	})

	out.Gateways = gwViews
	out.Redirects = rules
	return out
}

func (n *Network) redirectSummary(ctx context.Context) redirectCounts {
	r := n.remember(ctx, "redirects", func() any { return n.redirectsAnswer(ctx) }).(redirectsAnswer)
	return redirectCounts{
		Status:     r.Status,
		Configured: r.Configured,
		Active:     r.ActiveCount,
		Paused:     r.PausedCount,
		Drift:      r.DriftCount,
		Gateways:   len(r.Gateways),
	}
}

// ------------------------------------------------------------ mutations

type addRedirectsRequest struct {
	Domains   []string `json:"domains"`
	Domain    string   `json:"domain"`
	GatewayIP string   `json:"gatewayIp"`
	Group     string   `json:"group"`
}

type updateRedirectRequest struct {
	Domain       string  `json:"domain"`
	NewDomain    string  `json:"newDomain"`
	GatewayIP    string  `json:"gatewayIp"`
	NewGatewayIP string  `json:"newGatewayIp"`
	Enabled      *bool   `json:"enabled"`
	Group        *string `json:"group"`
}

type deleteRedirectRequest struct {
	Domain    string `json:"domain"`
	GatewayIP string `json:"gatewayIp"`
}

func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("expected one JSON object")
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

func (n *Network) syncGatewayMap(gw redirectGateway, stored []storedRedirect) error {
	if gw.MapFile == "" {
		return nil
	}
	active := []string{}
	for _, s := range stored {
		if s.GatewayIP == gw.IP && s.Enabled {
			active = append(active, s.Domain)
		}
	}
	return writeMapDomains(gw.MapFile, active)
}

func (n *Network) mergeExistingFromAdguard(ctx context.Context, stored []storedRedirect) ([]storedRedirect, agIndex, error) {
	rewrites, err := n.adguardRewrites(ctx)
	if err != nil {
		return nil, agIndex{}, err
	}
	agIdx := indexAdguardRewrites(rewrites)
	gwSet := map[string]bool{}
	for _, gw := range n.redirectGateways {
		gwSet[gw.IP] = true
	}
	byKey := map[string]storedRedirect{}
	for _, s := range stored {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}
	for dom, entries := range agIdx.byDomain {
		for _, rw := range entries {
			ip := strings.TrimSpace(rw.Answer)
			if !gwSet[ip] {
				continue
			}
			key := dom + "|" + ip
			if _, ok := byKey[key]; !ok {
				byKey[key] = storedRedirect{
					Domain:    dom,
					GatewayIP: ip,
					Enabled:   rw.isEnabled(),
					UpdatedAt: n.host.Now().UTC(),
				}
			}
		}
	}
	merged := make([]storedRedirect, 0, len(byKey))
	for _, v := range byKey {
		merged = append(merged, v)
	}
	return merged, agIdx, nil
}

func (n *Network) clearRedirectCache() {
	if n.answers != nil {
		delete(n.answers, "redirects")
	}
}

func mapValues(m map[string]storedRedirect) []storedRedirect {
	out := make([]storedRedirect, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func (n *Network) ensureAdguardEnabled(ctx context.Context, dom, gwIP string, agIdx agIndex) error {
	enMatch, disMatch, _, matching := agIdx.classify(dom, gwIP)
	if enMatch && !disMatch {
		return nil
	}
	// Replace any disabled entry for the same target so AdGuard holds one clean enabled rewrite.
	for _, rw := range matching {
		if !rw.isEnabled() {
			if err := n.adguardDelete(ctx, rw); err != nil {
				return err
			}
		}
	}
	if !enMatch {
		if err := n.adguardAdd(ctx, dom, gwIP); err != nil {
			return err
		}
	}
	return nil
}

func (n *Network) ensureAdguardAbsent(ctx context.Context, dom, gwIP string, agIdx agIndex) error {
	_, _, _, matching := agIdx.classify(dom, gwIP)
	for _, rw := range matching {
		if err := n.adguardDelete(ctx, rw); err != nil {
			return err
		}
	}
	return nil
}

func (n *Network) addRedirects(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if n.extraText("adguard_url") == "" || len(n.redirectGateways) == 0 {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}
	var req addRedirectsRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		return jsonAnswer(400, map[string]string{"error": err.Error()})
	}
	gw, ok := n.gatewayByIP(strings.TrimSpace(req.GatewayIP))
	if !ok {
		return jsonAnswer(422, map[string]string{"error": "Choose one of the configured redirect gateways"})
	}
	group, err := cleanRedirectGroup(req.Group)
	if err != nil {
		return jsonAnswer(422, map[string]string{"error": err.Error()})
	}
	rawDomains := append([]string{}, req.Domains...)
	if strings.TrimSpace(req.Domain) != "" {
		rawDomains = append(rawDomains, req.Domain)
	}
	if len(rawDomains) == 0 {
		return jsonAnswer(422, map[string]string{"error": "Enter at least one domain such as example.com or *.example.com"})
	}
	if len(rawDomains) > 50 {
		return jsonAnswer(422, map[string]string{"error": "Add up to 50 domains at a time"})
	}
	domains := make([]string, 0, len(rawDomains))
	seen := map[string]bool{}
	for _, raw := range rawDomains {
		d, derr := validateRedirectDomain(raw)
		if derr != nil {
			return jsonAnswer(422, map[string]string{"error": derr.Error()})
		}
		if !seen[d] {
			seen[d] = true
			domains = append(domains, d)
		}
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	stored, _, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, stored)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	byKey := map[string]storedRedirect{}
	for _, s := range merged {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}

	// Reject conflicts with other gateways or unrelated AdGuard rewrites before mutating anything.
	for _, d := range domains {
		for _, s := range merged {
			if s.Domain == d && s.GatewayIP != gw.IP {
				return jsonAnswer(409, map[string]string{"error": "Domain " + d + " is already configured on another VPN gateway"})
			}
		}
		if _, _, conflict, _ := agIdx.classify(d, gw.IP); conflict {
			return jsonAnswer(409, map[string]string{"error": "Domain " + d + " already has an AdGuard rewrite pointing to a different address"})
		}
	}

	now := n.host.Now().UTC()
	applied := 0
	for _, d := range domains {
		if err := n.ensureAdguardEnabled(ctx, d, gw.IP, agIdx); err != nil {
			if applied > 0 {
				_ = n.saveStoredRedirects(mapValues(byKey))
				_ = n.syncGatewayMap(gw, mapValues(byKey))
			}
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
		key := d + "|" + gw.IP
		byKey[key] = storedRedirect{
			Domain:      d,
			GatewayIP:   gw.IP,
			Group:       group,
			Enabled:     true,
			PendingSync: true,
			UpdatedAt:   now,
		}
		applied++
	}
	// Persist before map write so any map failure can be retried idempotently via Sync.
	if err := n.saveStoredRedirects(mapValues(byKey)); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	if err := n.syncGatewayMap(gw, mapValues(byKey)); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	for _, d := range domains {
		key := d + "|" + gw.IP
		s := byKey[key]
		s.PendingSync = false
		byKey[key] = s
	}
	_ = n.saveStoredRedirects(mapValues(byKey))
	return jsonAnswer(200, n.redirectsLocked(ctx))
}

func (n *Network) updateRedirect(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if n.extraText("adguard_url") == "" || len(n.redirectGateways) == 0 {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}
	var req updateRedirectRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		return jsonAnswer(400, map[string]string{"error": err.Error()})
	}
	dom, err := validateRedirectDomain(req.Domain)
	if err != nil {
		return jsonAnswer(422, map[string]string{"error": err.Error()})
	}
	targetDom := dom
	if strings.TrimSpace(req.NewDomain) != "" {
		targetDom, err = validateRedirectDomain(req.NewDomain)
		if err != nil {
			return jsonAnswer(422, map[string]string{"error": err.Error()})
		}
	}
	oldGW, ok := n.gatewayByIP(strings.TrimSpace(req.GatewayIP))
	if !ok {
		return jsonAnswer(422, map[string]string{"error": "Choose one of the configured redirect gateways"})
	}
	targetGW := oldGW
	if strings.TrimSpace(req.NewGatewayIP) != "" && strings.TrimSpace(req.NewGatewayIP) != oldGW.IP {
		targetGW, ok = n.gatewayByIP(strings.TrimSpace(req.NewGatewayIP))
		if !ok {
			return jsonAnswer(422, map[string]string{"error": "Choose one of the configured redirect gateways"})
		}
	}
	var newGroup *string
	if req.Group != nil {
		g, gerr := cleanRedirectGroup(*req.Group)
		if gerr != nil {
			return jsonAnswer(422, map[string]string{"error": gerr.Error()})
		}
		newGroup = &g
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	stored, _, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, stored)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	byKey := map[string]storedRedirect{}
	for _, s := range merged {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}
	oldKey := dom + "|" + oldGW.IP
	cur, exists := byKey[oldKey]
	if !exists {
		return jsonAnswer(404, map[string]string{"error": "Redirect not found"})
	}
	nextEnabled := cur.Enabled
	if req.Enabled != nil {
		nextEnabled = *req.Enabled
	}
	nextGroup := cur.Group
	if newGroup != nil {
		nextGroup = *newGroup
	}
	newKey := targetDom + "|" + targetGW.IP
	if newKey != oldKey {
		if _, clash := byKey[newKey]; clash {
			return jsonAnswer(409, map[string]string{"error": "A redirect for " + targetDom + " on " + targetGW.Name + " already exists"})
		}
		for k, s := range byKey {
			if k != oldKey && s.Domain == targetDom {
				return jsonAnswer(409, map[string]string{"error": "Domain " + targetDom + " is already configured on another VPN gateway"})
			}
		}
	}
	// Check for conflicting AdGuard rewrite on another non-old target.
	if nextEnabled {
		for _, rw := range agIdx.byDomain[targetDom] {
			ans := strings.TrimSpace(rw.Answer)
			if !rw.isEnabled() || ans == targetGW.IP || (targetDom == dom && ans == oldGW.IP) {
				continue
			}
			return jsonAnswer(409, map[string]string{"error": "Domain " + targetDom + " already has an AdGuard rewrite pointing to a different address"})
		}
	}

	// Add-before-delete on rename or gateway move so active routing is never interrupted if AdGuard fails.
	if nextEnabled {
		if err := n.ensureAdguardEnabled(ctx, targetDom, targetGW.IP, agIdx); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	}
	if newKey != oldKey {
		if err := n.ensureAdguardAbsent(ctx, dom, oldGW.IP, agIdx); err != nil {
			// New target may already be active; persist desired state with PendingSync so Sync can finish cleanup.
			delete(byKey, oldKey)
			byKey[newKey] = storedRedirect{Domain: targetDom, GatewayIP: targetGW.IP, Group: nextGroup, Enabled: nextEnabled, PendingSync: true, UpdatedAt: n.host.Now().UTC()}
			_ = n.saveStoredRedirects(mapValues(byKey))
			return jsonAnswer(502, map[string]string{"error": "New redirect added, but removing the old AdGuard entry failed. Use Sync now to retry."})
		}
		delete(byKey, oldKey)
	} else if !nextEnabled {
		if err := n.ensureAdguardAbsent(ctx, targetDom, targetGW.IP, agIdx); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	}

	byKey[newKey] = storedRedirect{
		Domain:      targetDom,
		GatewayIP:   targetGW.IP,
		Group:       nextGroup,
		Enabled:     nextEnabled,
		PendingSync: true,
		UpdatedAt:   n.host.Now().UTC(),
	}
	if err := n.saveStoredRedirects(mapValues(byKey)); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	if err := n.syncGatewayMap(targetGW, mapValues(byKey)); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	if targetGW.IP != oldGW.IP {
		if err := n.syncGatewayMap(oldGW, mapValues(byKey)); err != nil {
			return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the previous gateway allowlist failed. Use Sync now to retry."})
		}
	}
	s := byKey[newKey]
	s.PendingSync = false
	byKey[newKey] = s
	_ = n.saveStoredRedirects(mapValues(byKey))
	return jsonAnswer(200, n.redirectsLocked(ctx))
}

func (n *Network) deleteRedirect(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if n.extraText("adguard_url") == "" || len(n.redirectGateways) == 0 {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}
	var req deleteRedirectRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		return jsonAnswer(400, map[string]string{"error": err.Error()})
	}
	dom, err := validateRedirectDomain(req.Domain)
	if err != nil {
		return jsonAnswer(422, map[string]string{"error": err.Error()})
	}
	gw, ok := n.gatewayByIP(strings.TrimSpace(req.GatewayIP))
	if !ok {
		return jsonAnswer(422, map[string]string{"error": "Choose one of the configured redirect gateways"})
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	stored, _, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, stored)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	key := dom + "|" + gw.IP
	found := false
	next := make([]storedRedirect, 0, len(merged))
	for _, s := range merged {
		if s.Domain+"|"+s.GatewayIP == key {
			found = true
			continue
		}
		next = append(next, s)
	}
	_, _, _, matching := agIdx.classify(dom, gw.IP)
	if !found && len(matching) == 0 {
		return jsonAnswer(404, map[string]string{"error": "Redirect not found"})
	}
	if err := n.ensureAdguardAbsent(ctx, dom, gw.IP, agIdx); err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	if err := n.saveStoredRedirects(next); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	if err := n.syncGatewayMap(gw, next); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}

func (n *Network) syncRedirects(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) {
		return jsonAnswer(400, map[string]string{"error": "expected an empty JSON object"})
	}
	if n.extraText("adguard_url") == "" || len(n.redirectGateways) == 0 {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	stored, _, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, stored)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	for i := range merged {
		s := &merged[i]
		_, _, conflict, _ := agIdx.classify(s.Domain, s.GatewayIP)
		if conflict {
			continue
		}
		if s.Enabled {
			if err := n.ensureAdguardEnabled(ctx, s.Domain, s.GatewayIP, agIdx); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		} else {
			if err := n.ensureAdguardAbsent(ctx, s.Domain, s.GatewayIP, agIdx); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		}
		s.PendingSync = false
	}
	if err := n.saveStoredRedirects(merged); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	for _, gw := range n.redirectGateways {
		if err := n.syncGatewayMap(gw, merged); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not write SNI proxy allowlist for " + gw.Name})
		}
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}
