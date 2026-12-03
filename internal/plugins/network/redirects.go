package network

import (
	"bytes"
	"context"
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

type redirectGateway struct {
	ID      string
	Name    string
	IP      string
	MapFile string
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
	Domain string `json:"domain"`
	Answer string `json:"answer"`
}

type redirectGatewayView struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	IP            string `json:"ip"`
	MapConfigured bool   `json:"mapConfigured"`
	MapStatus     string `json:"mapStatus"`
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
	Status      string `json:"status"`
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
	Status        string                `json:"status"`
	Configured    bool                  `json:"configured"`
	AdguardStatus string                `json:"adguardStatus"`
	Message       string                `json:"message,omitempty"`
	GeneratedAt   time.Time             `json:"generatedAt"`
	Gateways      []redirectGatewayView `json:"gateways"`
	Redirects     []redirectRuleView    `json:"redirects"`
	ActiveCount   int                   `json:"activeCount"`
	PausedCount   int                   `json:"pausedCount"`
	DriftCount    int                   `json:"driftCount"`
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
		}
		seenIP[ipNorm] = true
		seenName[strings.ToLower(name)] = true
		id := strings.ToLower(strings.ReplaceAll(name, " ", "-"))
		out = append(out, redirectGateway{ID: id, Name: name, IP: ipNorm, MapFile: mapFile})
	}
	return out, nil
}

func validateMapPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\r\n\t\x00") {
		return errors.New("Allowlist path must be an absolute path ending in .map or .conf")
	}
	if filepath.Clean(p) != p || strings.Contains(p, "..") {
		return errors.New("Allowlist path must be a clean absolute path without '..'")
	}
	if !strings.HasSuffix(p, ".map") && !strings.HasSuffix(p, ".conf") {
		return errors.New("Allowlist path must end in .map or .conf")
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

func (n *Network) redirectStorePath() string {
	dir := n.host.CacheDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "vpn-redirects.json")
}

func (n *Network) loadStoredRedirects() ([]storedRedirect, error) {
	p := n.redirectStorePath()
	if p == "" {
		return []storedRedirect{}, nil
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return []storedRedirect{}, nil
	}
	if err != nil {
		return nil, err
	}
	var sf storedRedirectFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, err
	}
	if sf.Redirects == nil {
		return []storedRedirect{}, nil
	}
	return sf.Redirects, nil
}

func (n *Network) saveStoredRedirects(list []storedRedirect) error {
	p := n.redirectStorePath()
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].GatewayIP != list[j].GatewayIP {
			return list[i].GatewayIP < list[j].GatewayIP
		}
		return list[i].Domain < list[j].Domain
	})
	b, err := json.MarshalIndent(storedRedirectFile{Redirects: list}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, append(b, '\n'), 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(name)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ------------------------------------------------------------ AdGuard Home HTTP API

func (n *Network) adguardReq(ctx context.Context, method, path string, payload any, out any) error {
	base := n.extraText("adguard_url")
	if base == "" {
		return errors.New("AdGuard Home URL is not configured")
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return errors.New("invalid AdGuard request")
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
		return errors.New("AdGuard Home is unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errors.New("AdGuard Home rejected the configured credentials")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("AdGuard Home refused the request (HTTP %d)", resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, plugin.MaxHTTPBody)).Decode(out); err != nil {
			return errors.New("invalid AdGuard Home response")
		}
	}
	return nil
}

func (n *Network) adguardRewrites(ctx context.Context) ([]adguardRewrite, error) {
	var list []adguardRewrite
	if err := n.adguardReq(ctx, http.MethodGet, "/control/rewrite/list", nil, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func (n *Network) adguardAdd(ctx context.Context, domain, answer string) error {
	return n.adguardReq(ctx, http.MethodPost, "/control/rewrite/add", adguardRewrite{Domain: domain, Answer: answer}, nil)
}

func (n *Network) adguardDelete(ctx context.Context, domain, answer string) error {
	return n.adguardReq(ctx, http.MethodPost, "/control/rewrite/delete", adguardRewrite{Domain: domain, Answer: answer}, nil)
}

func (n *Network) adguardStatus(ctx context.Context) (string, error) {
	var st struct {
		Version string `json:"version"`
		Running bool   `json:"running"`
	}
	if err := n.adguardReq(ctx, http.MethodGet, "/control/status", nil, &st); err != nil {
		return "", err
	}
	if st.Version != "" {
		return "Version " + n.text(st.Version), nil
	}
	return "Connected", nil
}

// ------------------------------------------------------------ domains.map file helpers

func readMapDomains(path string) (map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSuffix(line, ";")
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "1" {
			set[strings.ToLower(fields[0])] = true
		}
	}
	return set, nil
}

func writeMapDomains(path string, domains []string) error {
	uniq := map[string]bool{}
	sorted := make([]string, 0, len(domains))
	for _, d := range domains {
		norm := strings.ToLower(strings.TrimSpace(d))
		if norm == "" || uniq[norm] {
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
	return writeFileAtomic(path, buf.Bytes(), 0o644)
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

	stored, err := n.loadStoredRedirects()
	if err != nil {
		stored = []storedRedirect{}
	}
	storedByKey := map[string]storedRedirect{}
	for _, s := range stored {
		storedByKey[strings.ToLower(s.Domain)+"|"+s.GatewayIP] = s
	}

	gwByIP := map[string]redirectGateway{}
	mapSets := map[string]map[string]bool{}
	mapErrs := map[string]string{}
	for _, gw := range n.redirectGateways {
		gwByIP[gw.IP] = gw
		if gw.MapFile != "" {
			set, merr := readMapDomains(gw.MapFile)
			if merr != nil {
				mapErrs[gw.IP] = "Allowlist file unavailable"
			} else {
				mapSets[gw.IP] = set
			}
		}
	}

	rewrites, agErr := n.adguardRewrites(ctx)
	agSet := map[string]bool{}
	if agErr != nil {
		out.AdguardStatus = "unavailable"
		out.Status = "unavailable"
		out.Message = agErr.Error()
	} else {
		out.AdguardStatus = "ok"
		out.Status = "ok"
		for _, rw := range rewrites {
			ip := strings.TrimSpace(rw.Answer)
			if _, ok := gwByIP[ip]; !ok {
				continue
			}
			dom := strings.ToLower(strings.TrimSpace(rw.Domain))
			if dom == "" {
				continue
			}
			key := dom + "|" + ip
			agSet[key] = true
			if _, exists := storedByKey[key]; !exists {
				storedByKey[key] = storedRedirect{
					Domain:    dom,
					GatewayIP: ip,
					Enabled:   true,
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
			} else {
				ms = "synced"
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
	expectedMap := map[string]map[string]bool{}
	for _, k := range keys {
		sr := storedByKey[k]
		gw, ok := gwByIP[sr.GatewayIP]
		if !ok {
			continue
		}
		inAG := agSet[k]
		var inMap *bool
		mapDrift := false
		if gw.MapFile != "" && mapErrs[gw.IP] == "" {
			present := mapSets[gw.IP][sr.Domain]
			inMap = &present
			if sr.Enabled && !present {
				mapDrift = true
			}
			if !sr.Enabled && present {
				mapDrift = true
			}
		}
		if sr.Enabled {
			if expectedMap[gw.IP] == nil {
				expectedMap[gw.IP] = map[string]bool{}
			}
			expectedMap[gw.IP][sr.Domain] = true
		}

		agDrift := out.AdguardStatus == "ok" && ((sr.Enabled && !inAG) || (!sr.Enabled && inAG))
		status := "paused"
		if sr.Enabled {
			status = "active"
		}
		if agDrift || mapDrift {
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
		case "drift":
			gwViews[idx].DriftCount++
			out.DriftCount++
			if mapDrift && gwViews[idx].MapStatus == "synced" {
				gwViews[idx].MapStatus = "drift"
			}
		}
		rules = append(rules, redirectRuleView{
			Domain:      n.text(sr.Domain),
			GatewayIP:   gw.IP,
			GatewayName: n.text(gw.Name),
			Group:       n.text(sr.Group),
			Enabled:     sr.Enabled,
			InAdguard:   inAG,
			InAllowlist: inMap,
			Status:      status,
		})
	}

	// Flag extra domains sitting in domains.map that have no enabled redirect.
	for i, gw := range n.redirectGateways {
		if gw.MapFile == "" || mapErrs[gw.IP] != "" {
			continue
		}
		for dom := range mapSets[gw.IP] {
			if !expectedMap[gw.IP][dom] {
				if gwViews[i].MapStatus == "synced" {
					gwViews[i].MapStatus = "drift"
				}
				gwViews[i].DriftCount++
				out.DriftCount++
			}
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

func (n *Network) mergeExistingFromAdguard(ctx context.Context, stored []storedRedirect) ([]storedRedirect, map[string]bool, error) {
	rewrites, err := n.adguardRewrites(ctx)
	if err != nil {
		return nil, nil, err
	}
	gwSet := map[string]bool{}
	for _, gw := range n.redirectGateways {
		gwSet[gw.IP] = true
	}
	agSet := map[string]bool{}
	byKey := map[string]storedRedirect{}
	for _, s := range stored {
		byKey[strings.ToLower(s.Domain)+"|"+s.GatewayIP] = s
	}
	for _, rw := range rewrites {
		ip := strings.TrimSpace(rw.Answer)
		if !gwSet[ip] {
			continue
		}
		dom := strings.ToLower(strings.TrimSpace(rw.Domain))
		if dom == "" {
			continue
		}
		key := dom + "|" + ip
		agSet[key] = true
		if _, ok := byKey[key]; !ok {
			byKey[key] = storedRedirect{
				Domain:    dom,
				GatewayIP: ip,
				Enabled:   true,
				UpdatedAt: n.host.Now().UTC(),
			}
		}
	}
	merged := make([]storedRedirect, 0, len(byKey))
	for _, v := range byKey {
		merged = append(merged, v)
	}
	return merged, agSet, nil
}

func (n *Network) clearRedirectCache() {
	if n.answers != nil {
		delete(n.answers, "redirects")
	}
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

	stored, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agSet, err := n.mergeExistingFromAdguard(ctx, stored)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	byKey := map[string]storedRedirect{}
	for _, s := range merged {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}
	now := n.host.Now().UTC()
	for _, d := range domains {
		key := d + "|" + gw.IP
		if !agSet[key] {
			if err := n.adguardAdd(ctx, d, gw.IP); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
			agSet[key] = true
		}
		byKey[key] = storedRedirect{
			Domain:    d,
			GatewayIP: gw.IP,
			Group:     group,
			Enabled:   true,
			UpdatedAt: now,
		}
	}
	next := make([]storedRedirect, 0, len(byKey))
	for _, v := range byKey {
		next = append(next, v)
	}
	if err := n.saveStoredRedirects(next); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	if err := n.syncGatewayMap(gw, next); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed"})
	}
	n.clearRedirectCache()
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

	stored, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agSet, err := n.mergeExistingFromAdguard(ctx, stored)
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
	}

	// Update AdGuard rewrites cleanly.
	if newKey != oldKey {
		if agSet[oldKey] {
			if err := n.adguardDelete(ctx, dom, oldGW.IP); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
			delete(agSet, oldKey)
		}
		delete(byKey, oldKey)
	}
	if nextEnabled && !agSet[newKey] {
		if err := n.adguardAdd(ctx, targetDom, targetGW.IP); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	} else if !nextEnabled && agSet[newKey] {
		if err := n.adguardDelete(ctx, targetDom, targetGW.IP); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	}

	byKey[newKey] = storedRedirect{
		Domain:    targetDom,
		GatewayIP: targetGW.IP,
		Group:     nextGroup,
		Enabled:   nextEnabled,
		UpdatedAt: n.host.Now().UTC(),
	}
	next := make([]storedRedirect, 0, len(byKey))
	for _, v := range byKey {
		next = append(next, v)
	}
	if err := n.saveStoredRedirects(next); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	if err := n.syncGatewayMap(oldGW, next); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed"})
	}
	if targetGW.IP != oldGW.IP {
		if err := n.syncGatewayMap(targetGW, next); err != nil {
			return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed"})
		}
	}
	n.clearRedirectCache()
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

	stored, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agSet, err := n.mergeExistingFromAdguard(ctx, stored)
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
	if !found && !agSet[key] {
		return jsonAnswer(404, map[string]string{"error": "Redirect not found"})
	}
	if agSet[key] {
		if err := n.adguardDelete(ctx, dom, gw.IP); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	}
	if err := n.saveStoredRedirects(next); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	if err := n.syncGatewayMap(gw, next); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed"})
	}
	n.clearRedirectCache()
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

	stored, err := n.loadStoredRedirects()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agSet, err := n.mergeExistingFromAdguard(ctx, stored)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	for _, s := range merged {
		key := s.Domain + "|" + s.GatewayIP
		if s.Enabled && !agSet[key] {
			if err := n.adguardAdd(ctx, s.Domain, s.GatewayIP); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
			agSet[key] = true
		} else if !s.Enabled && agSet[key] {
			if err := n.adguardDelete(ctx, s.Domain, s.GatewayIP); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
			delete(agSet, key)
		}
	}
	if err := n.saveStoredRedirects(merged); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	for _, gw := range n.redirectGateways {
		if err := n.syncGatewayMap(gw, merged); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not write SNI proxy allowlist for " + gw.Name})
		}
	}
	n.clearRedirectCache()
	return jsonAnswer(200, n.redirectsLocked(ctx))
}
