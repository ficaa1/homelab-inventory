package network

import (
	"bytes"
	"context"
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
	"syscall"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/fsx"
	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

const (
	maxMapFileBytes     = 1 << 20 // 1 MiB cap for domains.map and vpn-redirects.json
	maxAppliedFileBytes = 256     // SHA-256 hex receipt written by gateway reloader
	redirectsSubDir     = "vpn-redirects"
	mapFileBaseName     = "domains.map"
	appliedFileBaseName = "domains.map.applied"
)

type redirectGateway struct {
	ID, Name, IP string
	Allowlist    bool
}

type storedRedirect struct {
	Domain    string    `json:"domain"`
	GatewayIP string    `json:"gatewayIp"`
	Group     string    `json:"group,omitempty"`
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type storedRedirectFile struct {
	Redirects []storedRedirect `json:"redirects"`
}

type adguardRewrite struct {
	Domain  string `json:"domain"`
	Answer  string `json:"answer"`
	Enabled *bool  `json:"enabled,omitempty"`
}

func (r adguardRewrite) isEnabled() bool { return r.Enabled == nil || *r.Enabled }

type adguardRewriteUpdate struct {
	Target adguardRewrite `json:"target"`
	Update adguardRewrite `json:"update"`
}

type redirectGatewayView struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	IP            string `json:"ip"`
	MapConfigured bool   `json:"mapConfigured"`
	MapRef        string `json:"mapRef,omitempty"`
	MapStatus     string `json:"mapStatus"`
	MapError      string `json:"mapError,omitempty"`
	ActiveCount   int    `json:"activeCount"`
	PendingCount  int    `json:"pendingCount"`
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
	Status      string `json:"status"`
	DriftReason string `json:"driftReason,omitempty"`
}

type redirectCounts struct {
	Status     string `json:"status"`
	Configured bool   `json:"configured"`
	Active     int    `json:"active"`
	Pending    int    `json:"pending"`
	Paused     int    `json:"paused"`
	Drift      int    `json:"drift"`
	Gateways   int    `json:"gateways"`
}

type redirectsAnswer struct {
	Status                  string                `json:"status"`
	Configured              bool                  `json:"configured"`
	AdguardStatus           string                `json:"adguardStatus"`
	AdguardRewritesDisabled bool                  `json:"adguardRewritesDisabled,omitempty"`
	Message                 string                `json:"message,omitempty"`
	Diagnostics             []string              `json:"diagnostics,omitempty"`
	GeneratedAt             time.Time             `json:"generatedAt"`
	Gateways                []redirectGatewayView `json:"gateways"`
	Redirects               []redirectRuleView    `json:"redirects"`
	ActiveCount             int                   `json:"activeCount"`
	PendingCount            int                   `json:"pendingCount"`
	PausedCount             int                   `json:"pausedCount"`
	DriftCount              int                   `json:"driftCount"`
}

// ------------------------------------------------------------ validation

func slugGatewayID(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func parseRedirectGateways(raw string) ([]redirectGateway, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	fieldErr := func(msg string) error { return &plugin.FieldError{Key: "vpn_redirect_gateways", Message: msg} }
	var out []redirectGateway
	seenIP, seenID := map[string]bool{}, map[string]bool{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' }) {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		name, rest, ok := strings.Cut(entry, "=")
		name, rest = strings.TrimSpace(name), strings.TrimSpace(rest)
		if !ok || name == "" || rest == "" {
			return nil, fieldErr("Use Name=IP or Name=IP:allowlist entries separated by commas")
		}
		if len(name) > 40 || strings.ContainsAny(name, "=:<>\"\r\n\t/\\") {
			return nil, fieldErr("Gateway name must be 1–40 plain characters without =, :, slashes, quotes or brackets")
		}
		id := slugGatewayID(name)
		if id == "" {
			return nil, fieldErr("Gateway name must include at least one letter or digit")
		}
		ipStr, mode, _ := strings.Cut(rest, ":")
		ip := net.ParseIP(strings.TrimSpace(ipStr))
		if ip == nil || ip.To4() == nil {
			return nil, fieldErr("Use a valid IPv4 address for each gateway (for example RegionA=192.0.2.20)")
		}
		ipNorm := ip.To4().String()
		if seenIP[ipNorm] {
			return nil, fieldErr("Each redirect gateway must use a distinct IPv4 address")
		}
		if seenID[id] {
			return nil, fieldErr("Each redirect gateway must use a distinct name")
		}
		mode = strings.ToLower(strings.TrimSpace(mode))
		if mode != "" && mode != "allowlist" && mode != "map" {
			return nil, fieldErr("Use Name=IP or Name=IP:allowlist (allowlist files are staged inside the plugin cache directory)")
		}
		seenIP[ipNorm], seenID[id] = true, true
		out = append(out, redirectGateway{ID: id, Name: name, IP: ipNorm, Allowlist: mode != ""})
	}
	return out, nil
}

func validateRedirectDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return "", errors.New("Enter at least one domain such as example.com or *.example.com")
	}
	if strings.Contains(d, "://") || strings.ContainsAny(d, "/?#: \t\r\n;\"'\\") {
		return "", errors.New("Use a domain like example.com or *.example.com (no https://, port or path)")
	}
	check, wild := strings.CutPrefix(d, "*.")
	if strings.Contains(check, "*") {
		return "", errors.New("Wildcards are only allowed at the start as *.example.com")
	}
	if len(check) > 253 || !strings.Contains(check, ".") || strings.HasPrefix(check, ".") || strings.HasSuffix(check, ".") {
		return "", errors.New("Use a domain like example.com or *.example.com")
	}
	for _, l := range strings.Split(check, ".") {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return "", errors.New("Invalid domain label in " + raw)
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", errors.New("Invalid character in domain " + raw)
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
	if len(g) > 64 {
		return "", errors.New("Group name must be 64 characters or fewer")
	}
	for _, r := range g {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("Group name contains invalid control characters")
		}
	}
	return g, nil
}

// ------------------------------------------------------------ CacheDir file I/O

func readRegularFile(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errors.New("file must be a regular non-symlink file")
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("file must be a regular non-symlink file")
	}
	if fi.Size() > limit {
		return nil, errors.New("file exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return b, nil
}

func (n *Network) gatewayDir(gw redirectGateway, create bool) (string, error) {
	if n.host.CacheDir() == "" {
		return "", errors.New("plugin cache directory is unavailable")
	}
	if gw.ID == "" || strings.ContainsAny(gw.ID, "/\\.") {
		return "", errors.New("invalid gateway identifier")
	}
	base := filepath.Join(n.host.CacheDir(), redirectsSubDir)
	dir := filepath.Join(base, gw.ID)
	for _, d := range []string{base, dir} {
		fi, err := os.Lstat(d)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return "", err
			}
			if err := os.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return "", errors.New("allowlist directory must be a real non-symlink directory")
		}
	}
	return dir, nil
}

func (n *Network) loadStoredState() (storedRedirectFile, int, error) {
	if n.host.CacheDir() == "" {
		return storedRedirectFile{Redirects: []storedRedirect{}}, 0, nil
	}
	b, err := readRegularFile(filepath.Join(n.host.CacheDir(), "vpn-redirects.json"), maxMapFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return storedRedirectFile{Redirects: []storedRedirect{}}, 0, nil
	}
	if err != nil {
		return storedRedirectFile{}, 0, err
	}
	var sf storedRedirectFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return storedRedirectFile{}, 0, err
	}
	clean, skipped := make([]storedRedirect, 0, len(sf.Redirects)), 0
	for _, s := range sf.Redirects {
		dom, derr := validateRedirectDomain(s.Domain)
		ip := net.ParseIP(strings.TrimSpace(s.GatewayIP))
		grp, gerr := cleanRedirectGroup(s.Group)
		if derr != nil || ip == nil || ip.To4() == nil || gerr != nil {
			skipped++
			continue
		}
		s.Domain, s.GatewayIP, s.Group = dom, ip.To4().String(), grp
		clean = append(clean, s)
	}
	return storedRedirectFile{Redirects: clean}, skipped, nil
}

func (n *Network) saveStoredState(sf storedRedirectFile) error {
	if n.host.CacheDir() == "" {
		return nil
	}
	if err := os.MkdirAll(n.host.CacheDir(), 0o700); err != nil {
		return err
	}
	clean := make([]storedRedirect, 0, len(sf.Redirects))
	for _, s := range sf.Redirects {
		dom, err := validateRedirectDomain(s.Domain)
		ip := net.ParseIP(strings.TrimSpace(s.GatewayIP))
		if err != nil || ip == nil || ip.To4() == nil {
			continue
		}
		grp, _ := cleanRedirectGroup(s.Group)
		s.Domain, s.GatewayIP, s.Group = dom, ip.To4().String(), grp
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
	data := append(b, '\n')
	if int64(len(data)) > maxMapFileBytes {
		return errors.New("redirect state exceeds size limit")
	}
	return fsx.WriteAtomic(filepath.Join(n.host.CacheDir(), "vpn-redirects.json"), data, 0o600)
}

// ------------------------------------------------------------ AdGuard Home HTTP API

func (n *Network) adguardReq(ctx context.Context, method, path string, payload, out any) (int, error) {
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
	if u, p := n.extraText("adguard_user"), n.extraText("adguard_password"); u != "" || p != "" {
		req.SetBasicAuth(u, p)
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
		return resp.StatusCode, fmt.Errorf("AdGuard Home returned HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, plugin.MaxHTTPBody)).Decode(out); err != nil {
			return resp.StatusCode, errors.New("invalid JSON from AdGuard Home")
		}
	}
	return resp.StatusCode, nil
}

func (n *Network) adguardRewrites(ctx context.Context) ([]adguardRewrite, error) {
	var list []adguardRewrite
	_, err := n.adguardReq(ctx, http.MethodGet, "/control/rewrite/list", nil, &list)
	return list, err
}

func (n *Network) adguardRewritesEnabled(ctx context.Context) *bool {
	var cfg struct {
		Enabled bool `json:"enabled"`
	}
	if _, err := n.adguardReq(ctx, http.MethodGet, "/control/rewrite/settings", nil, &cfg); err != nil {
		return nil
	}
	return &cfg.Enabled
}

func (n *Network) adguardAdd(ctx context.Context, domain, answer string) error {
	en := true
	_, err := n.adguardReq(ctx, http.MethodPost, "/control/rewrite/add", adguardRewrite{Domain: domain, Answer: answer, Enabled: &en}, nil)
	return err
}

func (n *Network) adguardDelete(ctx context.Context, rw adguardRewrite) error {
	_, err := n.adguardReq(ctx, http.MethodPost, "/control/rewrite/delete", adguardRewrite{Domain: rw.Domain, Answer: rw.Answer}, nil)
	return err
}

func (n *Network) adguardStatus(ctx context.Context) (string, error) {
	var st struct {
		Version string `json:"version"`
	}
	if _, err := n.adguardReq(ctx, http.MethodGet, "/control/status", nil, &st); err != nil {
		return "", err
	}
	if st.Version != "" {
		return "Version " + n.text(st.Version), nil
	}
	return "Connected", nil
}

// ------------------------------------------------------------ domains.map helpers

type mapReadResult struct {
	exists  bool
	domains map[string]bool
	applied bool
}

func parseMapBytes(b []byte) (map[string]bool, error) {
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
			return nil, errors.New("Unsupported syntax in allowlist file")
		}
		fields := strings.Fields(strings.TrimSpace(strings.TrimSuffix(line, ";")))
		if len(fields) != 2 || fields[1] != "1" {
			return nil, errors.New("Unsupported syntax in allowlist file")
		}
		if strings.HasPrefix(fields[0], ".") {
			return nil, errors.New("Unsupported leading-dot entry in allowlist file; use *.example.com")
		}
		dom, err := validateRedirectDomain(fields[0])
		if err != nil {
			return nil, errors.New("Invalid domain entry in allowlist file")
		}
		set[dom] = true
	}
	return set, nil
}

func (n *Network) readGatewayMap(gw redirectGateway) (mapReadResult, error) {
	if !gw.Allowlist {
		return mapReadResult{}, nil
	}
	dir, err := n.gatewayDir(gw, false)
	if errors.Is(err, os.ErrNotExist) {
		return mapReadResult{domains: map[string]bool{}}, nil
	}
	if err != nil {
		return mapReadResult{}, err
	}
	b, err := readRegularFile(filepath.Join(dir, mapFileBaseName), maxMapFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return mapReadResult{domains: map[string]bool{}}, nil
	}
	if err != nil {
		return mapReadResult{}, err
	}
	set, err := parseMapBytes(b)
	if err != nil {
		return mapReadResult{}, err
	}
	sum := sha256.Sum256(b)
	applied := false
	if ab, err := readRegularFile(filepath.Join(dir, appliedFileBaseName), maxAppliedFileBytes); err == nil {
		applied = strings.EqualFold(strings.TrimSpace(string(ab)), hex.EncodeToString(sum[:]))
	}
	return mapReadResult{exists: true, domains: set, applied: applied}, nil
}

func (n *Network) validateGatewayMap(gw redirectGateway) error {
	if !gw.Allowlist {
		return nil
	}
	if _, err := n.readGatewayMap(gw); err != nil {
		return fmt.Errorf("Gateway %s allowlist was not modified: %s", gw.Name, err.Error())
	}
	return nil
}

func (n *Network) syncGatewayMap(gw redirectGateway, stored []storedRedirect) error {
	if !gw.Allowlist {
		return nil
	}
	if err := n.validateGatewayMap(gw); err != nil {
		return err
	}
	dir, err := n.gatewayDir(gw, true)
	if err != nil {
		return fmt.Errorf("Gateway %s allowlist was not modified: %s", gw.Name, err.Error())
	}
	uniq := map[string]bool{}
	var sorted []string
	for _, s := range stored {
		if s.GatewayIP != gw.IP || !s.Enabled {
			continue
		}
		norm, err := validateRedirectDomain(s.Domain)
		if err != nil {
			return errors.New("Refused to write invalid domain to allowlist file")
		}
		if !uniq[norm] {
			uniq[norm] = true
			sorted = append(sorted, norm)
		}
	}
	sort.Strings(sorted)
	var buf bytes.Buffer
	buf.WriteString("# Managed by homelab-inventory.\n")
	buf.WriteString("# Exact hostnames (example.com) and subdomain wildcards (*.example.com).\n")
	for _, d := range sorted {
		buf.WriteString(d + " 1;\n")
	}
	if int64(buf.Len()) > maxMapFileBytes {
		return errors.New("allowlist file exceeds size limit")
	}
	mapPath := filepath.Join(dir, mapFileBaseName)
	if cur, err := readRegularFile(mapPath, maxMapFileBytes); err == nil && bytes.Equal(cur, buf.Bytes()) {
		return nil
	}
	return fsx.WriteAtomic(mapPath, buf.Bytes(), 0o644)
}

// ------------------------------------------------------------ AdGuard index & queries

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

func (idx agIndex) classify(domain, gwIP string) (enabled, disabled, conflict bool, matching []adguardRewrite) {
	for _, rw := range idx.byDomain[domain] {
		if strings.TrimSpace(rw.Answer) == gwIP {
			matching = append(matching, rw)
			if rw.isEnabled() {
				enabled = true
			} else {
				disabled = true
			}
		} else if rw.isEnabled() {
			conflict = true
		}
	}
	return
}

func (n *Network) gatewayByIP(ip string) (redirectGateway, bool) {
	for _, gw := range n.redirectGateways {
		if gw.IP == ip {
			return gw, true
		}
	}
	return redirectGateway{}, false
}

func importUnstoredAdguardRewrites(agIdx agIndex, gwIPs map[string]bool, byKey map[string]storedRedirect, now time.Time) {
	for dom, entries := range agIdx.byDomain {
		seenIP := map[string]bool{}
		for _, rw := range entries {
			ip := strings.TrimSpace(rw.Answer)
			if !gwIPs[ip] || seenIP[ip] {
				continue
			}
			seenIP[ip] = true
			if _, exists := byKey[dom+"|"+ip]; exists {
				continue
			}
			en, _, _, _ := agIdx.classify(dom, ip)
			byKey[dom+"|"+ip] = storedRedirect{Domain: dom, GatewayIP: ip, Enabled: en, UpdatedAt: now}
		}
	}
}

func (n *Network) redirectsAnswer(ctx context.Context) redirectsAnswer {
	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	return n.redirectsLocked(ctx)
}

func (n *Network) redirectsLocked(ctx context.Context) redirectsAnswer {
	out := redirectsAnswer{
		Status: "not configured", AdguardStatus: "not configured",
		GeneratedAt: n.host.Now().UTC(),
		Gateways:    []redirectGatewayView{}, Redirects: []redirectRuleView{},
	}
	adguardURL := n.extraText("adguard_url")
	if adguardURL == "" || len(n.redirectGateways) == 0 {
		switch {
		case adguardURL == "" && len(n.redirectGateways) == 0:
			out.Message = "Configure AdGuard Home and at least one redirect gateway in Admin → Plugins → Network."
		case adguardURL == "":
			out.Message = "Set the AdGuard Home URL in Admin → Plugins → Network."
		default:
			out.Message = "Add at least one redirect gateway (Name=IP) in Admin → Plugins → Network."
		}
		return out
	}
	out.Configured = true

	sf, invalidStored, err := n.loadStoredState()
	if err != nil {
		sf = storedRedirectFile{}
		out.Diagnostics = append(out.Diagnostics, "Saved redirect metadata could not be read.")
	} else if invalidStored > 0 {
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Skipped %d invalid saved redirect entries.", invalidStored))
	}
	storedByKey := map[string]storedRedirect{}
	for _, s := range sf.Redirects {
		storedByKey[s.Domain+"|"+s.GatewayIP] = s
	}

	gwByIP, gwIPs := map[string]redirectGateway{}, map[string]bool{}
	mapRes, mapErrs := map[string]mapReadResult{}, map[string]string{}
	gwViews, gwIndex := make([]redirectGatewayView, 0, len(n.redirectGateways)), map[string]int{}
	for i, gw := range n.redirectGateways {
		gwByIP[gw.IP], gwIPs[gw.IP], gwIndex[gw.IP] = gw, true, i
		ms, me, mref := "not configured", "", ""
		if gw.Allowlist {
			mref = redirectsSubDir + "/" + gw.ID + "/" + mapFileBaseName
			if mr, merr := n.readGatewayMap(gw); merr != nil {
				mapErrs[gw.IP], ms, me = merr.Error(), "unavailable", merr.Error()
			} else {
				mapRes[gw.IP] = mr
				if mr.exists && mr.applied {
					ms = "synced"
				} else {
					ms = "pending"
				}
			}
		}
		gwViews = append(gwViews, redirectGatewayView{
			ID: gw.ID, Name: n.text(gw.Name), IP: gw.IP,
			MapConfigured: gw.Allowlist, MapRef: mref, MapStatus: ms, MapError: me,
		})
	}

	var agIdx agIndex
	if rewrites, agErr := n.adguardRewrites(ctx); agErr != nil {
		out.AdguardStatus, out.Status, out.Message = "unavailable", "unavailable", agErr.Error()
	} else {
		out.AdguardStatus, out.Status = "ok", "ok"
		if en := n.adguardRewritesEnabled(ctx); en != nil && !*en {
			out.AdguardRewritesDisabled = true
			out.Diagnostics = append(out.Diagnostics, "AdGuard Home DNS rewrites are globally disabled.")
		}
		agIdx = indexAdguardRewrites(rewrites)
		if agIdx.invalid > 0 {
			out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Skipped %d AdGuard rewrite entries with invalid hostnames.", agIdx.invalid))
		}
		importUnstoredAdguardRewrites(agIdx, gwIPs, storedByKey, time.Time{})
	}

	knownMapDomains := map[string]map[string]bool{}
	rules := make([]redirectRuleView, 0, len(storedByKey))
	for _, sr := range storedByKey {
		gw, ok := gwByIP[sr.GatewayIP]
		if !ok {
			continue
		}
		if knownMapDomains[gw.IP] == nil {
			knownMapDomains[gw.IP] = map[string]bool{}
		}
		knownMapDomains[gw.IP][sr.Domain] = true

		var enAG, disAG, conflict bool
		if out.AdguardStatus == "ok" {
			enAG, disAG, conflict, _ = agIdx.classify(sr.Domain, gw.IP)
		}

		var inMap *bool
		var mapDrift, mapPendingReload bool
		var reasons []string
		if out.AdguardStatus == "ok" {
			if sr.Enabled && !enAG {
				if disAG {
					reasons = append(reasons, "Disabled in AdGuard")
				} else {
					reasons = append(reasons, "Missing from AdGuard")
				}
			} else if !sr.Enabled && enAG {
				reasons = append(reasons, "Still active in AdGuard")
			}
		}
		agDrift := len(reasons) > 0
		if gw.Allowlist && mapErrs[gw.IP] == "" {
			present := mapRes[gw.IP].domains[sr.Domain]
			inMap = &present
			if sr.Enabled && !present {
				mapDrift = true
				reasons = append(reasons, "Missing from allowlist")
			} else if !sr.Enabled && present {
				mapDrift = true
				reasons = append(reasons, "Still present in allowlist")
			} else if sr.Enabled && present && !mapRes[gw.IP].applied {
				mapPendingReload = true
			}
		}
		if conflict {
			reasons = append(reasons, "Conflicting AdGuard rewrite points to another target")
		}
		if sr.Enabled && out.AdguardRewritesDisabled {
			reasons = append(reasons, "AdGuard DNS rewrites are globally disabled")
		}
		if mapPendingReload && len(reasons) == 0 {
			reasons = append(reasons, "Allowlist written; awaiting gateway reload")
		}

		status := "paused"
		switch {
		case conflict:
			status = "conflict"
		case agDrift || mapDrift:
			status = "drift"
		case !sr.Enabled:
		case out.AdguardStatus != "ok":
			status = "unavailable"
			if len(reasons) == 0 {
				reasons = append(reasons, "AdGuard status unverified")
			}
		case out.AdguardRewritesDisabled:
			status = "disabled"
		case mapPendingReload || (gw.Allowlist && mapErrs[gw.IP] != ""):
			status = "pending"
		default:
			status = "active"
		}

		idx := gwIndex[gw.IP]
		switch status {
		case "active":
			gwViews[idx].ActiveCount++
			out.ActiveCount++
		case "pending":
			gwViews[idx].PendingCount++
			out.PendingCount++
		case "paused":
			gwViews[idx].PausedCount++
			out.PausedCount++
		case "disabled", "drift", "conflict":
			gwViews[idx].DriftCount++
			out.DriftCount++
			if mapDrift && (gwViews[idx].MapStatus == "synced" || gwViews[idx].MapStatus == "pending") {
				gwViews[idx].MapStatus = "drift"
			}
		}
		rules = append(rules, redirectRuleView{
			Domain: n.text(sr.Domain), GatewayIP: gw.IP, GatewayName: n.text(gw.Name),
			Group: n.text(sr.Group), Enabled: sr.Enabled, InAdguard: enAG,
			InAllowlist: inMap, Status: status, DriftReason: strings.Join(reasons, " · "),
		})
	}

	for i, gw := range n.redirectGateways {
		if gw.Allowlist && mapErrs[gw.IP] == "" {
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
		if out.Status == "ok" && gwViews[i].MapStatus == "unavailable" {
			out.Status = "partial"
		}
	}

	sort.Slice(rules, func(i, j int) bool {
		gi, gj := strings.ToLower(rules[i].Group), strings.ToLower(rules[j].Group)
		if gi != gj {
			return gi != "" && (gj == "" || gi < gj)
		}
		if rules[i].GatewayName != rules[j].GatewayName {
			return rules[i].GatewayName < rules[j].GatewayName
		}
		return rules[i].Domain < rules[j].Domain
	})
	out.Gateways, out.Redirects = gwViews, rules
	return out
}

func (n *Network) redirectSummary(ctx context.Context) redirectCounts {
	r := n.remember(ctx, "redirects", func() any { return n.redirectsAnswer(ctx) }).(redirectsAnswer)
	return redirectCounts{
		Status: r.Status, Configured: r.Configured,
		Active: r.ActiveCount, Pending: r.PendingCount, Paused: r.PausedCount, Drift: r.DriftCount,
		Gateways: len(r.Gateways),
	}
}

// ------------------------------------------------------------ mutations

func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

func (n *Network) loadAndMergeRedirects(ctx context.Context) (storedRedirectFile, map[string]storedRedirect, agIndex, int, error) {
	sf, _, err := n.loadStoredState()
	if err != nil {
		return storedRedirectFile{}, nil, agIndex{}, 500, errors.New("Could not read saved redirects")
	}
	rewrites, err := n.adguardRewrites(ctx)
	if err != nil {
		return storedRedirectFile{}, nil, agIndex{}, 502, err
	}
	agIdx := indexAdguardRewrites(rewrites)
	gwSet := make(map[string]bool, len(n.redirectGateways))
	for _, gw := range n.redirectGateways {
		gwSet[gw.IP] = true
	}
	byKey := make(map[string]storedRedirect, len(sf.Redirects))
	for _, s := range sf.Redirects {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}
	importUnstoredAdguardRewrites(agIdx, gwSet, byKey, n.host.Now().UTC())
	return sf, byKey, agIdx, 0, nil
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

// ensureAdguardEnabled preserves any live enabled copy (AdGuard deletes by
// domain+answer regardless of enabled flag), re-enables a single disabled copy
// via PUT /control/rewrite/update, and falls back to add when absent.
func (n *Network) ensureAdguardEnabled(ctx context.Context, dom, gwIP string, agIdx agIndex) error {
	enMatch, disMatch, _, matching := agIdx.classify(dom, gwIP)
	if enMatch {
		return nil
	}
	if disMatch && len(matching) == 1 {
		en := true
		status, err := n.adguardReq(ctx, http.MethodPut, "/control/rewrite/update", adguardRewriteUpdate{
			Target: matching[0],
			Update: adguardRewrite{Domain: matching[0].Domain, Answer: gwIP, Enabled: &en},
		}, nil)
		if err == nil {
			return nil
		}
		if status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
			return err
		}
		if derr := n.adguardDelete(ctx, matching[0]); derr != nil {
			return derr
		}
		return n.adguardAdd(ctx, dom, gwIP)
	}
	if disMatch {
		for _, rw := range matching {
			if derr := n.adguardDelete(ctx, rw); derr != nil {
				return derr
			}
		}
	}
	return n.adguardAdd(ctx, dom, gwIP)
}

func (n *Network) ensureAdguardAbsent(ctx context.Context, dom, gwIP string, agIdx agIndex) error {
	_, _, _, matching := agIdx.classify(dom, gwIP)
	seen := map[string]bool{}
	for _, rw := range matching {
		if pair := rw.Domain + "|" + rw.Answer; !seen[pair] {
			seen[pair] = true
			if err := n.adguardDelete(ctx, rw); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *Network) redirectsConfigured() bool {
	return n.extraText("adguard_url") != "" && len(n.redirectGateways) > 0
}

func (n *Network) addRedirects(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if !n.redirectsConfigured() {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}
	var req struct {
		Domains   []string `json:"domains"`
		Domain    string   `json:"domain"`
		GatewayIP string   `json:"gatewayIp"`
		Group     string   `json:"group"`
	}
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
	domains, seen := make([]string, 0, len(rawDomains)), map[string]bool{}
	for _, raw := range rawDomains {
		d, err := validateRedirectDomain(raw)
		if err != nil {
			return jsonAnswer(422, map[string]string{"error": err.Error()})
		}
		if !seen[d] {
			seen[d] = true
			domains = append(domains, d)
		}
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	if err := n.validateGatewayMap(gw); err != nil {
		return jsonAnswer(409, map[string]string{"error": err.Error()})
	}
	sf, byKey, agIdx, code, err := n.loadAndMergeRedirects(ctx)
	if err != nil {
		return jsonAnswer(code, map[string]string{"error": err.Error()})
	}
	for _, d := range domains {
		for _, s := range byKey {
			if s.Domain == d && s.GatewayIP != gw.IP {
				return jsonAnswer(409, map[string]string{"error": "Domain " + d + " is already configured on another VPN gateway"})
			}
		}
		if _, _, conflict, _ := agIdx.classify(d, gw.IP); conflict {
			return jsonAnswer(409, map[string]string{"error": "Domain " + d + " already has an AdGuard rewrite pointing to a different address"})
		}
	}

	now := n.host.Now().UTC()
	planned := make(map[string]storedRedirect, len(byKey)+len(domains))
	for k, v := range byKey {
		planned[k] = v
	}
	for _, d := range domains {
		planned[d+"|"+gw.IP] = storedRedirect{Domain: d, GatewayIP: gw.IP, Group: group, Enabled: true, UpdatedAt: now}
	}
	if err := n.syncGatewayMap(gw, mapValues(planned)); err != nil {
		return jsonAnswer(502, map[string]string{"error": "Could not stage the SNI proxy allowlist: " + err.Error()})
	}
	applied := 0
	for _, d := range domains {
		if err := n.ensureAdguardEnabled(ctx, d, gw.IP, agIdx); err != nil {
			if applied > 0 {
				sf.Redirects = mapValues(byKey)
				_ = n.saveStoredState(sf)
			}
			_ = n.syncGatewayMap(gw, mapValues(byKey))
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
		byKey[d+"|"+gw.IP] = storedRedirect{Domain: d, GatewayIP: gw.IP, Group: group, Enabled: true, UpdatedAt: now}
		applied++
	}
	sf.Redirects = mapValues(byKey)
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state: " + err.Error()})
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}

func (n *Network) updateRedirect(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if !n.redirectsConfigured() {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}
	var req struct {
		Domain       string  `json:"domain"`
		NewDomain    string  `json:"newDomain"`
		GatewayIP    string  `json:"gatewayIp"`
		NewGatewayIP string  `json:"newGatewayIp"`
		Enabled      *bool   `json:"enabled"`
		Group        *string `json:"group"`
	}
	if err := decodeStrictJSON(body, &req); err != nil {
		return jsonAnswer(400, map[string]string{"error": err.Error()})
	}
	dom, err := validateRedirectDomain(req.Domain)
	if err != nil {
		return jsonAnswer(422, map[string]string{"error": err.Error()})
	}
	targetDom := dom
	if strings.TrimSpace(req.NewDomain) != "" {
		if targetDom, err = validateRedirectDomain(req.NewDomain); err != nil {
			return jsonAnswer(422, map[string]string{"error": err.Error()})
		}
	}
	oldGW, ok := n.gatewayByIP(strings.TrimSpace(req.GatewayIP))
	if !ok {
		return jsonAnswer(422, map[string]string{"error": "Choose one of the configured redirect gateways"})
	}
	targetGW := oldGW
	if ng := strings.TrimSpace(req.NewGatewayIP); ng != "" && ng != oldGW.IP {
		if targetGW, ok = n.gatewayByIP(ng); !ok {
			return jsonAnswer(422, map[string]string{"error": "Choose one of the configured redirect gateways"})
		}
	}
	var newGroup *string
	if req.Group != nil {
		g, err := cleanRedirectGroup(*req.Group)
		if err != nil {
			return jsonAnswer(422, map[string]string{"error": err.Error()})
		}
		newGroup = &g
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	if err := n.validateGatewayMap(oldGW); err != nil {
		return jsonAnswer(409, map[string]string{"error": err.Error()})
	}
	if targetGW.IP != oldGW.IP {
		if err := n.validateGatewayMap(targetGW); err != nil {
			return jsonAnswer(409, map[string]string{"error": err.Error()})
		}
	}
	sf, byKey, agIdx, code, err := n.loadAndMergeRedirects(ctx)
	if err != nil {
		return jsonAnswer(code, map[string]string{"error": err.Error()})
	}
	oldKey := dom + "|" + oldGW.IP
	cur, exists := byKey[oldKey]
	if !exists {
		return jsonAnswer(404, map[string]string{"error": "Redirect not found"})
	}
	nextEnabled, nextGroup := cur.Enabled, cur.Group
	if req.Enabled != nil {
		nextEnabled = *req.Enabled
	}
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
	if nextEnabled {
		for _, rw := range agIdx.byDomain[targetDom] {
			ans := strings.TrimSpace(rw.Answer)
			if rw.isEnabled() && ans != targetGW.IP && !(targetDom == dom && ans == oldGW.IP) {
				return jsonAnswer(409, map[string]string{"error": "Domain " + targetDom + " already has an AdGuard rewrite pointing to a different address"})
			}
		}
	}

	now := n.host.Now().UTC()
	if nextEnabled && targetGW.Allowlist {
		preMap := make(map[string]storedRedirect, len(byKey)+1)
		for k, v := range byKey {
			preMap[k] = v
		}
		preMap[newKey] = storedRedirect{Domain: targetDom, GatewayIP: targetGW.IP, Group: nextGroup, Enabled: true, UpdatedAt: now}
		if err := n.syncGatewayMap(targetGW, mapValues(preMap)); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not prepare target gateway allowlist: " + err.Error()})
		}
	}
	if nextEnabled {
		if err := n.ensureAdguardEnabled(ctx, targetDom, targetGW.IP, agIdx); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	} else if err := n.ensureAdguardAbsent(ctx, targetDom, targetGW.IP, agIdx); err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	delete(byKey, oldKey)
	byKey[newKey] = storedRedirect{Domain: targetDom, GatewayIP: targetGW.IP, Group: nextGroup, Enabled: nextEnabled, UpdatedAt: now}
	sf.Redirects = mapValues(byKey)
	if newKey != oldKey {
		if err := n.ensureAdguardAbsent(ctx, dom, oldGW.IP, agIdx); err != nil {
			_ = n.saveStoredState(sf)
			return jsonAnswer(502, map[string]string{"error": "New redirect added, but removing the old AdGuard entry failed. Use Sync now to complete cleanup."})
		}
	}
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state: " + err.Error()})
	}
	if err := n.syncGatewayMap(targetGW, sf.Redirects); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	if targetGW.IP != oldGW.IP {
		if err := n.syncGatewayMap(oldGW, sf.Redirects); err != nil {
			return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the previous gateway allowlist failed. Use Sync now to retry."})
		}
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}

func (n *Network) deleteRedirect(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if !n.redirectsConfigured() {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}
	var req struct {
		Domain    string `json:"domain"`
		GatewayIP string `json:"gatewayIp"`
	}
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

	if err := n.validateGatewayMap(gw); err != nil {
		return jsonAnswer(409, map[string]string{"error": err.Error()})
	}
	sf, byKey, agIdx, code, err := n.loadAndMergeRedirects(ctx)
	if err != nil {
		return jsonAnswer(code, map[string]string{"error": err.Error()})
	}
	key := dom + "|" + gw.IP
	_, found := byKey[key]
	_, _, _, matching := agIdx.classify(dom, gw.IP)
	if !found && len(matching) == 0 {
		return jsonAnswer(404, map[string]string{"error": "Redirect not found"})
	}
	if err := n.ensureAdguardAbsent(ctx, dom, gw.IP, agIdx); err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	delete(byKey, key)
	sf.Redirects = mapValues(byKey)
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state: " + err.Error()})
	}
	if err := n.syncGatewayMap(gw, sf.Redirects); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}

func (n *Network) syncRedirects(ctx context.Context, body []byte) (plugin.APIResponse, error) {
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) {
		return jsonAnswer(400, map[string]string{"error": "expected an empty JSON object"})
	}
	if !n.redirectsConfigured() {
		return jsonAnswer(409, map[string]string{"error": "Configure AdGuard Home and a redirect gateway in Admin → Plugins → Network first"})
	}

	n.redirectMu.Lock()
	defer n.redirectMu.Unlock()
	defer n.clearRedirectCache()

	gwSet := make(map[string]bool, len(n.redirectGateways))
	for _, gw := range n.redirectGateways {
		if err := n.validateGatewayMap(gw); err != nil {
			return jsonAnswer(409, map[string]string{"error": err.Error()})
		}
		gwSet[gw.IP] = true
	}
	sf, byKey, agIdx, code, err := n.loadAndMergeRedirects(ctx)
	if err != nil {
		return jsonAnswer(code, map[string]string{"error": err.Error()})
	}
	merged := mapValues(byKey)

	// 1. Stage allowlists before publishing DNS (keeping live paused entries until deleted).
	staged := make([]storedRedirect, 0, len(merged))
	for _, s := range merged {
		if !gwSet[s.GatewayIP] {
			continue
		}
		if s.Enabled {
			staged = append(staged, s)
		} else if en, _, _, _ := agIdx.classify(s.Domain, s.GatewayIP); en {
			staged = append(staged, storedRedirect{Domain: s.Domain, GatewayIP: s.GatewayIP, Enabled: true})
		}
	}
	for _, gw := range n.redirectGateways {
		if err := n.syncGatewayMap(gw, staged); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not stage SNI proxy allowlist for " + gw.Name + ": " + err.Error()})
		}
	}

	// 2. Reconcile configured gateways against AdGuard.
	for _, s := range merged {
		if !gwSet[s.GatewayIP] {
			continue
		}
		if s.Enabled {
			if _, _, conflict, _ := agIdx.classify(s.Domain, s.GatewayIP); conflict {
				continue
			}
			if err := n.ensureAdguardEnabled(ctx, s.Domain, s.GatewayIP, agIdx); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		} else if err := n.ensureAdguardAbsent(ctx, s.Domain, s.GatewayIP, agIdx); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	}

	// 3. Finalize allowlists and save state.
	for _, gw := range n.redirectGateways {
		if err := n.syncGatewayMap(gw, merged); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not write SNI proxy allowlist for " + gw.Name + ": " + err.Error()})
		}
	}
	sf.Redirects = merged
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state: " + err.Error()})
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}
