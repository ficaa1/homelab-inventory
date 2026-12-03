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
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ficaa1/homelab-inventory/internal/plugin"
)

const (
	maxMapFileBytes     = 1 << 20 // 1 MiB cap for domains.map reads
	maxAppliedFileBytes = 256     // SHA-256 hex receipt written by gateway reloader
	redirectsSubDir     = "vpn-redirects"
	mapFileBaseName     = "domains.map"
	appliedFileBaseName = "domains.map.applied"
)

type redirectGateway struct {
	ID        string
	Name      string
	IP        string
	Allowlist bool
}

type storedRedirect struct {
	Domain      string    `json:"domain"`
	GatewayIP   string    `json:"gatewayIp"`
	Group       string    `json:"group,omitempty"`
	Enabled     bool      `json:"enabled"`
	PendingSync bool      `json:"pendingSync,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type pendingRedirectKey struct {
	Domain    string `json:"domain"`
	GatewayIP string `json:"gatewayIp"`
}

type pendingRedirectOp struct {
	Kind         string               `json:"kind"` // "add", "update", "delete"
	OldDomain    string               `json:"oldDomain,omitempty"`
	OldGatewayIP string               `json:"oldGatewayIp,omitempty"`
	ExtraOld     []pendingRedirectKey `json:"extraOld,omitempty"`
	NewDomain    string               `json:"newDomain,omitempty"`
	NewGatewayIP string               `json:"newGatewayIp,omitempty"`
	Group        string               `json:"group,omitempty"`
	Enabled      bool                 `json:"enabled"`
	CreatedAt    time.Time            `json:"createdAt"`
}

func (op pendingRedirectOp) oldKeys() []pendingRedirectKey {
	newKey := op.NewDomain + "|" + op.NewGatewayIP
	seen := map[string]bool{}
	out := make([]pendingRedirectKey, 0, 1+len(op.ExtraOld))
	add := func(dom, ip string) {
		if dom == "" || ip == "" {
			return
		}
		k := dom + "|" + ip
		if k == newKey || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, pendingRedirectKey{Domain: dom, GatewayIP: ip})
	}
	add(op.OldDomain, op.OldGatewayIP)
	for _, ex := range op.ExtraOld {
		add(ex.Domain, ex.GatewayIP)
	}
	return out
}

type storedRedirectFile struct {
	Redirects  []storedRedirect    `json:"redirects"`
	PendingOps []pendingRedirectOp `json:"pendingOps,omitempty"`
}

type adguardRewrite struct {
	Domain  string `json:"domain"`
	Answer  string `json:"answer"`
	Enabled *bool  `json:"enabled,omitempty"`
}

func (r adguardRewrite) isEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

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
	MapStatus     string `json:"mapStatus"` // "synced", "pending", "drift", "unavailable", "not configured"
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
	Status      string `json:"status"` // "active", "pending", "paused", "drift", "conflict", "disabled"
	DriftReason string `json:"driftReason,omitempty"`
	PendingSync bool   `json:"pendingSync,omitempty"`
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
	PendingCount            int                   `json:"pendingCount"`
	PausedCount             int                   `json:"pausedCount"`
	DriftCount              int                   `json:"driftCount"`
	PendingOpsCount         int                   `json:"pendingOpsCount,omitempty"`
}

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
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' })
	out := make([]redirectGateway, 0, len(parts))
	seenIP := map[string]bool{}
	seenID := map[string]bool{}
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 || eq == len(entry)-1 {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Use Name=IP or Name=IP:allowlist entries separated by commas"}
		}
		name := strings.TrimSpace(entry[:eq])
		rest := strings.TrimSpace(entry[eq+1:])
		if len(name) == 0 || len(name) > 40 || strings.ContainsAny(name, "=:<>\"\r\n\t/\\") {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Gateway name must be 1–40 plain characters without =, :, slashes, quotes or brackets"}
		}
		id := slugGatewayID(name)
		if id == "" {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Gateway name must include at least one letter or digit"}
		}
		ipStr, mode := rest, ""
		if colon := strings.IndexByte(rest, ':'); colon >= 0 {
			ipStr = strings.TrimSpace(rest[:colon])
			mode = strings.ToLower(strings.TrimSpace(rest[colon+1:]))
		}
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.To4() == nil {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Use a valid IPv4 address for each gateway (for example RegionA=192.0.2.20)"}
		}
		ipNorm := ip.To4().String()
		if seenIP[ipNorm] {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Each redirect gateway must use a distinct IPv4 address"}
		}
		if seenID[id] {
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Each redirect gateway must use a distinct name"}
		}
		allowlist := false
		switch mode {
		case "":
		case "allowlist", "map":
			allowlist = true
		default:
			return nil, &plugin.FieldError{Key: "vpn_redirect_gateways", Message: "Use Name=IP or Name=IP:allowlist (allowlist files are staged inside the plugin cache directory)"}
		}
		seenIP[ipNorm] = true
		seenID[id] = true
		out = append(out, redirectGateway{ID: id, Name: name, IP: ipNorm, Allowlist: allowlist})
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

// ------------------------------------------------------------ CacheDir-confined, handle-anchored file helpers

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// openCacheRoot opens Host.CacheDir() as a verified os.Root handle without
// crossing outside the plugin cache boundary.
func (n *Network) openCacheRoot(create bool) (*os.Root, error) {
	dir := n.host.CacheDir()
	if dir == "" {
		return nil, errors.New("plugin cache directory is unavailable")
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.OpenRoot(dir)
}

func openSubRoot(parent *os.Root, name string, create bool, perm os.FileMode) (*os.Root, error) {
	openDirNoFollow := func() (*os.File, error) {
		return parent.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	}
	df, err := openDirNoFollow()
	if errors.Is(err, os.ErrNotExist) && create {
		if mkErr := parent.Mkdir(name, perm); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		}
		df, err = openDirNoFollow()
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return nil, errors.New("allowlist directory must be a real non-symlink directory")
		}
		return nil, err
	}
	defer df.Close()
	fi1, err := df.Stat()
	if err != nil || !fi1.IsDir() {
		return nil, errors.New("allowlist directory must be a real non-symlink directory")
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	fi2, err := sub.Stat(".")
	if err != nil || !os.SameFile(fi1, fi2) {
		sub.Close()
		return nil, errors.New("allowlist directory changed while opening")
	}
	return sub, nil
}

// openGatewayRoot returns a single verified os.Root anchored at
// <CacheDir>/vpn-redirects/<gw.ID>. All subsequent stat/read/write/rename/fsync
// operations use this single handle, avoiding path-reopen races and preventing
// any access outside Host.CacheDir().
func (n *Network) openGatewayRoot(gw redirectGateway, create bool) (*os.Root, error) {
	if gw.ID == "" || strings.ContainsAny(gw.ID, "/\\.") {
		return nil, errors.New("invalid gateway identifier")
	}
	cacheRoot, err := n.openCacheRoot(create)
	if err != nil {
		return nil, err
	}
	defer cacheRoot.Close()

	baseRoot, err := openSubRoot(cacheRoot, redirectsSubDir, create, 0o755)
	if err != nil {
		return nil, err
	}
	defer baseRoot.Close()

	return openSubRoot(baseRoot, gw.ID, create, 0o755)
}

func writeFileInRootAtomic(root *os.Root, base string, data []byte, perm os.FileMode) error {
	if existing, err := root.OpenFile(base, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil {
		fi, serr := existing.Stat()
		existing.Close()
		if serr != nil || !fi.Mode().IsRegular() {
			return errors.New("target file must be a regular non-symlink file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		if errors.Is(err, syscall.ELOOP) {
			return errors.New("target file must be a regular non-symlink file")
		}
		return err
	}
	tmpName := ".tmp-" + base + "-" + randomHex(8)
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, perm)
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
	dirFile, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}

func readBoundedRegularFile(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errors.New("allowlist must be a regular non-symlink file")
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("allowlist must be a regular non-symlink file")
	}
	if fi.Size() > limit {
		return nil, errors.New("allowlist file exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("allowlist file exceeds size limit")
	}
	return b, nil
}

// ------------------------------------------------------------ local state store

func (n *Network) loadStoredState() (storedRedirectFile, int, error) {
	if n.host.CacheDir() == "" {
		return storedRedirectFile{Redirects: []storedRedirect{}}, 0, nil
	}
	root, err := n.openCacheRoot(false)
	if errors.Is(err, os.ErrNotExist) {
		return storedRedirectFile{Redirects: []storedRedirect{}}, 0, nil
	}
	if err != nil {
		return storedRedirectFile{}, 0, err
	}
	defer root.Close()

	b, err := readBoundedRegularFile(root, "vpn-redirects.json", maxMapFileBytes)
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
	cleanRedirects := make([]storedRedirect, 0, len(sf.Redirects))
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
		cleanRedirects = append(cleanRedirects, s)
	}
	cleanOps := make([]pendingRedirectOp, 0, len(sf.PendingOps))
	for _, op := range sf.PendingOps {
		valid := true
		if op.OldDomain != "" {
			if d, e := validateRedirectDomain(op.OldDomain); e == nil {
				op.OldDomain = d
			} else {
				valid = false
			}
		}
		if op.NewDomain != "" {
			if d, e := validateRedirectDomain(op.NewDomain); e == nil {
				op.NewDomain = d
			} else {
				valid = false
			}
		}
		if op.OldGatewayIP != "" {
			if ip := net.ParseIP(strings.TrimSpace(op.OldGatewayIP)); ip != nil && ip.To4() != nil {
				op.OldGatewayIP = ip.To4().String()
			} else {
				valid = false
			}
		}
		if op.NewGatewayIP != "" {
			if ip := net.ParseIP(strings.TrimSpace(op.NewGatewayIP)); ip != nil && ip.To4() != nil {
				op.NewGatewayIP = ip.To4().String()
			} else {
				valid = false
			}
		}
		if op.Group != "" {
			if g, e := cleanRedirectGroup(op.Group); e == nil {
				op.Group = g
			} else {
				valid = false
			}
		}
		if len(op.ExtraOld) > 0 {
			cleanExtra := make([]pendingRedirectKey, 0, len(op.ExtraOld))
			for _, ex := range op.ExtraOld {
				d, derr := validateRedirectDomain(ex.Domain)
				ip := net.ParseIP(strings.TrimSpace(ex.GatewayIP))
				if derr != nil || ip == nil || ip.To4() == nil {
					valid = false
					break
				}
				cleanExtra = append(cleanExtra, pendingRedirectKey{Domain: d, GatewayIP: ip.To4().String()})
			}
			op.ExtraOld = cleanExtra
		}
		if valid {
			cleanOps = append(cleanOps, op)
		} else {
			skipped++
		}
	}
	return storedRedirectFile{Redirects: cleanRedirects, PendingOps: cleanOps}, skipped, nil
}

func (n *Network) saveStoredState(sf storedRedirectFile) error {
	if n.host.CacheDir() == "" {
		return nil
	}
	root, err := n.openCacheRoot(true)
	if err != nil {
		return err
	}
	defer root.Close()

	clean := make([]storedRedirect, 0, len(sf.Redirects))
	for _, s := range sf.Redirects {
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
	sf.Redirects = clean
	b, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	data := append(b, '\n')
	if int64(len(data)) > maxMapFileBytes {
		return errors.New("redirect state exceeds size limit")
	}
	return writeFileInRootAtomic(root, "vpn-redirects.json", data, 0o600)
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

func (n *Network) adguardUpdate(ctx context.Context, target, updated adguardRewrite) (int, error) {
	return n.adguardReq(ctx, http.MethodPut, "/control/rewrite/update", adguardRewriteUpdate{Target: target, Update: updated}, nil)
}

func (n *Network) adguardDelete(ctx context.Context, rw adguardRewrite) error {
	// AdGuard deletes by exact domain and answer.
	_, err := n.adguardReq(ctx, http.MethodPost, "/control/rewrite/delete", adguardRewrite{Domain: rw.Domain, Answer: rw.Answer}, nil)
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
	exists  bool
	domains map[string]bool
	applied bool // true only when sibling domains.map.applied matches the file's SHA-256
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
		line = strings.TrimSpace(strings.TrimSuffix(line, ";"))
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != "1" {
			return nil, errors.New("Unsupported syntax in allowlist file")
		}
		if strings.HasPrefix(fields[0], ".") {
			return nil, errors.New("Unsupported leading-dot entry in allowlist file; use *.example.com")
		}
		dom, verr := validateRedirectDomain(fields[0])
		if verr != nil {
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
	root, err := n.openGatewayRoot(gw, false)
	if errors.Is(err, os.ErrNotExist) {
		return mapReadResult{exists: false, domains: map[string]bool{}}, nil
	}
	if err != nil {
		return mapReadResult{}, err
	}
	defer root.Close()
	return readMapFromRoot(root)
}

func readMapFromRoot(root *os.Root) (mapReadResult, error) {
	b, err := readBoundedRegularFile(root, mapFileBaseName, maxMapFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return mapReadResult{exists: false, domains: map[string]bool{}}, nil
	}
	if err != nil {
		return mapReadResult{}, err
	}
	set, err := parseMapBytes(b)
	if err != nil {
		return mapReadResult{}, err
	}
	sum := sha256.Sum256(b)
	wantHash := hex.EncodeToString(sum[:])
	applied := false
	if ab, aerr := readBoundedRegularFile(root, appliedFileBaseName, maxAppliedFileBytes); aerr == nil {
		if strings.EqualFold(strings.TrimSpace(string(ab)), wantHash) {
			applied = true
		}
	}
	return mapReadResult{exists: true, domains: set, applied: applied}, nil
}

// gatewayMapHandle keeps a validated gateway os.Root open across the full
// lifecycle of a mutation (preflight, staging, and finalization) so the path
// is never closed and reopened between checks and writes.
type gatewayMapHandle struct {
	gw   redirectGateway
	root *os.Root
}

func (h *gatewayMapHandle) Close() {
	if h != nil && h.root != nil {
		_ = h.root.Close()
		h.root = nil
	}
}

// openValidatedGatewayMap opens a gateway's allowlist root and validates any
// pre-existing domains.map on that handle before a mutation runs.
func (n *Network) openValidatedGatewayMap(gw redirectGateway, create bool) (*gatewayMapHandle, error) {
	if !gw.Allowlist {
		return &gatewayMapHandle{gw: gw}, nil
	}
	root, err := n.openGatewayRoot(gw, create)
	if err != nil {
		return nil, fmt.Errorf("Gateway %s allowlist was not modified: %s", gw.Name, err.Error())
	}
	if _, err := readMapFromRoot(root); err != nil {
		root.Close()
		return nil, fmt.Errorf("Gateway %s allowlist was not modified: %s", gw.Name, err.Error())
	}
	return &gatewayMapHandle{gw: gw, root: root}, nil
}

func (n *Network) writeGatewayMapHandle(h *gatewayMapHandle, domains []string) error {
	if h == nil || !h.gw.Allowlist {
		return nil
	}
	if h.root == nil {
		return errors.New("gateway allowlist handle is not open")
	}
	// Re-validate existing map on the SAME open handle before replacing it.
	if _, err := readMapFromRoot(h.root); err != nil {
		return fmt.Errorf("Gateway %s allowlist was not modified: %s", h.gw.Name, err.Error())
	}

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
	if int64(buf.Len()) > maxMapFileBytes {
		return errors.New("allowlist file exceeds size limit")
	}
	return writeFileInRootAtomic(h.root, mapFileBaseName, buf.Bytes(), 0o644)
}

func (n *Network) syncGatewayMapHandle(h *gatewayMapHandle, stored []storedRedirect) error {
	if h == nil || !h.gw.Allowlist {
		return nil
	}
	active := []string{}
	for _, s := range stored {
		if s.GatewayIP == h.gw.IP && s.Enabled {
			active = append(active, s.Domain)
		}
	}
	return n.writeGatewayMapHandle(h, active)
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

func pendingSupersededKeys(ops []pendingRedirectOp) map[string]bool {
	superseded := map[string]bool{}
	for _, op := range ops {
		for _, k := range op.oldKeys() {
			superseded[k.Domain+"|"+k.GatewayIP] = true
		}
	}
	return superseded
}

// prunePendingOpsForKey removes or trims prior journal entries whose
// destination matches key so a subsequent delete or edit never gets undone by
// an earlier pending op during Sync. If a trimmed op still has different old
// sources awaiting cleanup, they are kept as delete-only ops. When clearOld is
// true (e.g. re-adding or enabling key), any stale delete/old-source cleanup
// for key is also removed so Sync never deletes the freshly added redirect.
func prunePendingOpsForKey(ops []pendingRedirectOp, key string, clearOld bool) []pendingRedirectOp {
	if len(ops) == 0 {
		return ops
	}
	out := make([]pendingRedirectOp, 0, len(ops))
	for _, op := range ops {
		oldKey := op.OldDomain + "|" + op.OldGatewayIP
		newKey := op.NewDomain + "|" + op.NewGatewayIP
		if clearOld {
			if op.OldDomain != "" && op.OldGatewayIP != "" && oldKey == key {
				op.OldDomain = ""
				op.OldGatewayIP = ""
				oldKey = "|"
			}
			if len(op.ExtraOld) > 0 {
				kept := make([]pendingRedirectKey, 0, len(op.ExtraOld))
				for _, ex := range op.ExtraOld {
					if ex.Domain+"|"+ex.GatewayIP != key {
						kept = append(kept, ex)
					}
				}
				op.ExtraOld = kept
			}
			if op.NewDomain == "" && len(op.oldKeys()) == 0 {
				continue
			}
		}
		if newKey == key {
			for _, k := range op.oldKeys() {
				if k.Domain+"|"+k.GatewayIP == key {
					continue
				}
				out = append(out, pendingRedirectOp{
					Kind:         "delete",
					OldDomain:    k.Domain,
					OldGatewayIP: k.GatewayIP,
					CreatedAt:    op.CreatedAt,
				})
			}
			continue
		}
		out = append(out, op)
	}
	return out
}

// prunePendingOpsForAdd strips stale delete/old-source cleanup entries for key
// while keeping any pending move whose destination is key intact (so retrying
// a failed rename A->B via Add never converts A->B into a standalone delete of
// A before B is published).
func prunePendingOpsForAdd(ops []pendingRedirectOp, key string) []pendingRedirectOp {
	if len(ops) == 0 {
		return ops
	}
	out := make([]pendingRedirectOp, 0, len(ops))
	for _, op := range ops {
		oldKey := op.OldDomain + "|" + op.OldGatewayIP
		if op.OldDomain != "" && op.OldGatewayIP != "" && oldKey == key {
			op.OldDomain = ""
			op.OldGatewayIP = ""
		}
		if len(op.ExtraOld) > 0 {
			kept := make([]pendingRedirectKey, 0, len(op.ExtraOld))
			for _, ex := range op.ExtraOld {
				if ex.Domain+"|"+ex.GatewayIP != key {
					kept = append(kept, ex)
				}
			}
			op.ExtraOld = kept
		}
		if op.NewDomain == "" && len(op.oldKeys()) == 0 {
			continue
		}
		out = append(out, op)
	}
	return out
}

// extractPendingOpsForUpdate removes prior journal entries whose destination is
// oldKey and returns their old sources to be carried on the new update op (so
// an A->B->C chained edit never deletes A before C is published).
func extractPendingOpsForUpdate(ops []pendingRedirectOp, oldKey, newKey string, nextEnabled bool) ([]pendingRedirectOp, []pendingRedirectKey) {
	if len(ops) == 0 {
		return ops, nil
	}
	var carried []pendingRedirectKey
	seen := map[string]bool{}
	addCarried := func(k pendingRedirectKey) {
		ks := k.Domain + "|" + k.GatewayIP
		if ks == oldKey || ks == newKey || seen[ks] {
			return
		}
		seen[ks] = true
		carried = append(carried, k)
	}
	remaining := make([]pendingRedirectOp, 0, len(ops))
	for _, op := range ops {
		if op.NewDomain+"|"+op.NewGatewayIP == oldKey {
			for _, k := range op.oldKeys() {
				addCarried(k)
			}
			continue
		}
		remaining = append(remaining, op)
	}
	if nextEnabled && newKey == oldKey {
		remaining = prunePendingOpsForKey(remaining, oldKey, true)
	}
	if newKey != oldKey {
		remaining = prunePendingOpsForKey(remaining, newKey, nextEnabled)
	}
	return remaining, carried
}

// preserveLivePendingSources returns base plus any pending-op old sources whose
// AdGuard DNS rewrite is still enabled, ensuring unrelated mutations on that
// gateway never strip a domain from domains.map while DNS still routes to it.
func preserveLivePendingSources(base []storedRedirect, ops []pendingRedirectOp, agIdx agIndex) []storedRedirect {
	if len(ops) == 0 {
		return base
	}
	out := make([]storedRedirect, 0, len(base)+len(ops))
	out = append(out, base...)
	for _, op := range ops {
		for _, k := range op.oldKeys() {
			if en, _, _, _ := agIdx.classify(k.Domain, k.GatewayIP); en {
				out = append(out, storedRedirect{Domain: k.Domain, GatewayIP: k.GatewayIP, Enabled: true})
			}
		}
	}
	return out
}

// pendingMoveHasConflict reports whether op's destination domain is already
// claimed by an enabled AdGuard rewrite that Sync will not clean up. A source
// rewrite on a retired gateway is NOT exempted because Sync will not delete it.
func pendingMoveHasConflict(op pendingRedirectOp, agIdx agIndex, gwSet map[string]bool) bool {
	if op.NewDomain == "" || op.NewGatewayIP == "" || !op.Enabled {
		return false
	}
	exempt := map[string]bool{op.NewGatewayIP: true}
	for _, k := range op.oldKeys() {
		if k.Domain == op.NewDomain && gwSet[k.GatewayIP] {
			exempt[k.GatewayIP] = true
		}
	}
	for _, rw := range agIdx.byDomain[op.NewDomain] {
		ans := strings.TrimSpace(rw.Answer)
		if !rw.isEnabled() || exempt[ans] {
			continue
		}
		return true
	}
	return false
}

// importUnstoredAdguardRewrites merges unmanaged AdGuard entries pointing at
// configured gateways into byKey. Using agIdx.classify ensures any live enabled
// copy marks the imported rule enabled regardless of duplicate ordering.
func importUnstoredAdguardRewrites(agIdx agIndex, gwIPs map[string]bool, superseded map[string]bool, byKey map[string]storedRedirect, now time.Time) {
	for dom, entries := range agIdx.byDomain {
		seenIP := map[string]bool{}
		for _, rw := range entries {
			ip := strings.TrimSpace(rw.Answer)
			if !gwIPs[ip] || seenIP[ip] {
				continue
			}
			seenIP[ip] = true
			key := dom + "|" + ip
			if superseded[key] {
				continue
			}
			if _, exists := byKey[key]; exists {
				continue
			}
			enMatch, _, _, _ := agIdx.classify(dom, ip)
			byKey[key] = storedRedirect{
				Domain:    dom,
				GatewayIP: ip,
				Enabled:   enMatch,
				UpdatedAt: now,
			}
		}
	}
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

	sf, invalidStored, err := n.loadStoredState()
	if err != nil {
		sf = storedRedirectFile{Redirects: []storedRedirect{}}
		out.Diagnostics = append(out.Diagnostics, "Saved redirect metadata could not be read.")
	} else if invalidStored > 0 {
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("Skipped %d invalid saved redirect entries.", invalidStored))
	}
	superseded := pendingSupersededKeys(sf.PendingOps)
	storedByKey := map[string]storedRedirect{}
	for _, s := range sf.Redirects {
		storedByKey[s.Domain+"|"+s.GatewayIP] = s
	}

	gwByIP := map[string]redirectGateway{}
	mapRes := map[string]mapReadResult{}
	mapErrs := map[string]string{}
	for _, gw := range n.redirectGateways {
		gwByIP[gw.IP] = gw
		if gw.Allowlist {
			mr, merr := n.readGatewayMap(gw)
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
		gwIPs := map[string]bool{}
		for ip := range gwByIP {
			gwIPs[ip] = true
		}
		importUnstoredAdguardRewrites(agIdx, gwIPs, superseded, storedByKey, time.Time{})
	}

	if len(sf.PendingOps) > 0 {
		out.PendingOpsCount = len(sf.PendingOps)
		out.Diagnostics = append(out.Diagnostics, fmt.Sprintf("%d redirect change(s) did not finish applying. Use Sync now to complete reconciliation.", len(sf.PendingOps)))
	}

	gwViews := make([]redirectGatewayView, 0, len(n.redirectGateways))
	gwIndex := map[string]int{}
	for i, gw := range n.redirectGateways {
		ms := "not configured"
		me := ""
		mref := ""
		if gw.Allowlist {
			mref = redirectsSubDir + "/" + gw.ID + "/" + mapFileBaseName
			if e, bad := mapErrs[gw.IP]; bad {
				ms = "unavailable"
				me = e
			} else if !mapRes[gw.IP].exists {
				ms = "pending"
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
			MapConfigured: gw.Allowlist,
			MapRef:        mref,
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
		mapPendingReload := false
		if gw.Allowlist && mapErrs[gw.IP] == "" {
			present := mapRes[gw.IP].domains[sr.Domain]
			inMap = &present
			if sr.Enabled && !present {
				mapDrift = true
				mapReason = "Missing from allowlist"
			} else if !sr.Enabled && present {
				mapDrift = true
				mapReason = "Still present in allowlist"
			} else if sr.Enabled && present && !mapRes[gw.IP].applied {
				mapPendingReload = true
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
		if sr.Enabled && out.AdguardRewritesDisabled {
			reasons = append(reasons, "AdGuard DNS rewrites are globally disabled")
		}
		if mapPendingReload && len(reasons) == 0 {
			reasons = append(reasons, "Allowlist written; awaiting gateway reload")
		}

		status := "paused"
		if conflict {
			status = "conflict"
		} else if agDrift || mapDrift || sr.PendingSync {
			status = "drift"
		} else if sr.Enabled {
			switch {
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
		case "disabled":
			gwViews[idx].DriftCount++
			out.DriftCount++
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

	// Count any unresolved pending operations that still have an old AdGuard entry lingering.
	for _, op := range sf.PendingOps {
		if op.OldDomain != "" && op.OldGatewayIP != "" && out.AdguardStatus == "ok" {
			oldKey := op.OldDomain + "|" + op.OldGatewayIP
			newKey := op.NewDomain + "|" + op.NewGatewayIP
			if oldKey != newKey {
				if _, _, _, oldMatches := agIdx.classify(op.OldDomain, op.OldGatewayIP); len(oldMatches) > 0 {
					if idx, ok := gwIndex[op.OldGatewayIP]; ok {
						gwViews[idx].DriftCount++
					}
					out.DriftCount++
				}
			}
		}
	}

	// Flag untracked domains sitting in domains.map (paused rules already accounted for above).
	for i, gw := range n.redirectGateways {
		if !gw.Allowlist || mapErrs[gw.IP] != "" {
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
		Pending:    r.PendingCount,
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

func (n *Network) mergeExistingFromAdguard(ctx context.Context, sf storedRedirectFile) ([]storedRedirect, agIndex, error) {
	rewrites, err := n.adguardRewrites(ctx)
	if err != nil {
		return nil, agIndex{}, err
	}
	agIdx := indexAdguardRewrites(rewrites)
	superseded := pendingSupersededKeys(sf.PendingOps)
	gwSet := map[string]bool{}
	for _, gw := range n.redirectGateways {
		gwSet[gw.IP] = true
	}
	byKey := map[string]storedRedirect{}
	for _, s := range sf.Redirects {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}
	importUnstoredAdguardRewrites(agIdx, gwSet, superseded, byKey, n.host.Now().UTC())
	return mapValues(byKey), agIdx, nil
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

// ensureAdguardEnabled preserves any already-enabled matching entry (avoiding
// AdGuard's delete-by-domain-and-answer removing a live copy), uses PUT
// /control/rewrite/update when a single disabled entry exists, and falls back
// to add when absent.
func (n *Network) ensureAdguardEnabled(ctx context.Context, dom, gwIP string, agIdx agIndex) error {
	enMatch, disMatch, _, matching := agIdx.classify(dom, gwIP)
	if enMatch {
		// An enabled rewrite already points dom -> gwIP; never call delete here
		// because AdGuard deletes by (domain, answer) regardless of enabled flag.
		return nil
	}
	if disMatch && len(matching) == 1 {
		en := true
		status, err := n.adguardUpdate(ctx, matching[0], adguardRewrite{Domain: matching[0].Domain, Answer: gwIP, Enabled: &en})
		if err == nil {
			return nil
		}
		if status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
			return err
		}
		// Legacy AdGuard without /control/rewrite/update: delete disabled copy then add.
		if derr := n.adguardDelete(ctx, matching[0]); derr != nil {
			return derr
		}
		return n.adguardAdd(ctx, dom, gwIP)
	}
	if disMatch {
		// Multiple disabled copies and no live copy: delete disabled copies and add one enabled rewrite.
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
		pair := rw.Domain + "|" + rw.Answer
		if seen[pair] {
			continue
		}
		seen[pair] = true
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

	// Open and validate any existing allowlist once for the full request lifecycle.
	gwHandle, err := n.openValidatedGatewayMap(gw, true)
	if err != nil {
		return jsonAnswer(409, map[string]string{"error": err.Error()})
	}
	defer gwHandle.Close()

	sf, _, err := n.loadStoredState()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, sf)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	byKey := map[string]storedRedirect{}
	for _, s := range merged {
		byKey[s.Domain+"|"+s.GatewayIP] = s
	}

	// Reject conflicts before mutating anything.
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
	origOps := append([]pendingRedirectOp(nil), sf.PendingOps...)
	planned := map[string]storedRedirect{}
	for k, v := range byKey {
		planned[k] = v
	}
	for _, d := range domains {
		key := d + "|" + gw.IP
		sf.PendingOps = prunePendingOpsForAdd(sf.PendingOps, key)
		planned[key] = storedRedirect{Domain: d, GatewayIP: gw.IP, Group: group, Enabled: true, PendingSync: true, UpdatedAt: now}
	}

	// Write-ahead: persist intent (with group and PendingSync) and stage allowlist
	// BEFORE touching AdGuard so a timeout after AdGuard accepts never loses group or intent.
	sf.Redirects = mapValues(planned)
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state: " + err.Error()})
	}
	if err := n.syncGatewayMapHandle(gwHandle, preserveLivePendingSources(sf.Redirects, sf.PendingOps, agIdx)); err != nil {
		sf.Redirects = mapValues(byKey)
		sf.PendingOps = origOps
		_ = n.saveStoredState(sf)
		return jsonAnswer(502, map[string]string{"error": "Could not stage the SNI proxy allowlist: " + err.Error()})
	}

	for i, d := range domains {
		key := d + "|" + gw.IP
		if err := n.ensureAdguardEnabled(ctx, d, gw.IP, agIdx); err != nil {
			// Keep domains[0..i] (0..i-1 confirmed, i attempted and possibly accepted before timeout),
			// drop strictly unattempted domains[i+1:], and preserve prior pending ops for unattempted domains.
			for _, unattempted := range domains[i+1:] {
				uKey := unattempted + "|" + gw.IP
				if orig, existed := byKey[uKey]; existed {
					planned[uKey] = orig
				} else {
					delete(planned, uKey)
				}
			}
			sf.PendingOps = append([]pendingRedirectOp(nil), origOps...)
			for _, attempted := range domains[:i+1] {
				sf.PendingOps = prunePendingOpsForAdd(sf.PendingOps, attempted+"|"+gw.IP)
			}
			sf.Redirects = mapValues(planned)
			_ = n.saveStoredState(sf)
			_ = n.syncGatewayMapHandle(gwHandle, preserveLivePendingSources(sf.Redirects, sf.PendingOps, agIdx))
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
		planned[key] = storedRedirect{
			Domain:      d,
			GatewayIP:   gw.IP,
			Group:       group,
			Enabled:     true,
			PendingSync: false,
			UpdatedAt:   now,
		}
	}
	sf.Redirects = mapValues(planned)
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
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

	// Open and validate affected gateway allowlist handles once and keep them
	// open across staging, DNS mutation, and finalization.
	oldHandle, err := n.openValidatedGatewayMap(oldGW, true)
	if err != nil {
		return jsonAnswer(409, map[string]string{"error": err.Error()})
	}
	defer oldHandle.Close()
	targetHandle := oldHandle
	if targetGW.IP != oldGW.IP {
		targetHandle, err = n.openValidatedGatewayMap(targetGW, true)
		if err != nil {
			return jsonAnswer(409, map[string]string{"error": err.Error()})
		}
		defer targetHandle.Close()
	}

	sf, _, err := n.loadStoredState()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, sf)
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
	prunedOps, carriedOld := extractPendingOpsForUpdate(sf.PendingOps, oldKey, newKey, nextEnabled)
	if nextEnabled {
		exempt := map[string]bool{targetGW.IP: true}
		if targetDom == dom {
			exempt[oldGW.IP] = true
		}
		for _, ck := range carriedOld {
			if ck.Domain == targetDom {
				if _, configured := n.gatewayByIP(ck.GatewayIP); configured {
					exempt[ck.GatewayIP] = true
				}
			}
		}
		for _, rw := range agIdx.byDomain[targetDom] {
			ans := strings.TrimSpace(rw.Answer)
			if !rw.isEnabled() || exempt[ans] {
				continue
			}
			return jsonAnswer(409, map[string]string{"error": "Domain " + targetDom + " already has an AdGuard rewrite pointing to a different address"})
		}
	}

	now := n.host.Now().UTC()
	// 1. Stage destination allowlist on the already-open handle before switching live DNS.
	if nextEnabled && targetGW.Allowlist {
		preMap := map[string]storedRedirect{}
		for k, v := range byKey {
			preMap[k] = v
		}
		preMap[newKey] = storedRedirect{Domain: targetDom, GatewayIP: targetGW.IP, Group: nextGroup, Enabled: true, UpdatedAt: now}
		if err := n.syncGatewayMapHandle(targetHandle, preserveLivePendingSources(mapValues(preMap), sf.PendingOps, agIdx)); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not prepare target gateway allowlist: " + err.Error()})
		}
	}

	// 2. Persist the pending operation before mutating AdGuard so Sync can finish cleanup cleanly after any failure.
	// Carry any prior pending source(s) from an interrupted move onto ExtraOld so a chained A->B->C edit
	// never deletes A before C is published.
	extraHandles := map[string]*gatewayMapHandle{}
	defer func() {
		for _, h := range extraHandles {
			h.Close()
		}
	}()
	for _, ck := range carriedOld {
		if ck.GatewayIP == oldGW.IP || ck.GatewayIP == targetGW.IP {
			continue
		}
		if _, opened := extraHandles[ck.GatewayIP]; opened {
			continue
		}
		if egw, ok := n.gatewayByIP(ck.GatewayIP); ok && egw.Allowlist {
			eh, herr := n.openValidatedGatewayMap(egw, true)
			if herr != nil {
				return jsonAnswer(409, map[string]string{"error": herr.Error()})
			}
			extraHandles[egw.IP] = eh
		}
	}
	op := pendingRedirectOp{
		Kind:         "update",
		OldDomain:    dom,
		OldGatewayIP: oldGW.IP,
		ExtraOld:     carriedOld,
		NewDomain:    targetDom,
		NewGatewayIP: targetGW.IP,
		Group:        nextGroup,
		Enabled:      nextEnabled,
		CreatedAt:    now,
	}
	delete(byKey, oldKey)
	byKey[newKey] = storedRedirect{
		Domain:      targetDom,
		GatewayIP:   targetGW.IP,
		Group:       nextGroup,
		Enabled:     nextEnabled,
		PendingSync: true,
		UpdatedAt:   now,
	}
	sf.Redirects = mapValues(byKey)
	sf.PendingOps = prunedOps
	opIdx := len(sf.PendingOps)
	sf.PendingOps = append(sf.PendingOps, op)
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save pending redirect operation: " + err.Error()})
	}

	// 3. Add-before-delete on rename or gateway move so live routing is never dropped if AdGuard fails.
	if nextEnabled {
		if err := n.ensureAdguardEnabled(ctx, targetDom, targetGW.IP, agIdx); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	} else {
		if err := n.ensureAdguardAbsent(ctx, targetDom, targetGW.IP, agIdx); err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
	}
	if newKey != oldKey || len(op.ExtraOld) > 0 {
		for _, okKey := range op.oldKeys() {
			if _, ok := n.gatewayByIP(okKey.GatewayIP); !ok {
				continue
			}
			if err := n.ensureAdguardAbsent(ctx, okKey.Domain, okKey.GatewayIP, agIdx); err != nil {
				return jsonAnswer(502, map[string]string{"error": "New redirect added, but removing the old AdGuard entry failed. Use Sync now to complete cleanup."})
			}
		}
	}

	// 4. Finalize allowlist maps via the already-open handles, keeping any other
	// unrelated pending ops' live sources intact.
	otherOps := append(append([]pendingRedirectOp(nil), sf.PendingOps[:opIdx]...), sf.PendingOps[opIdx+1:]...)
	finalMapRules := preserveLivePendingSources(sf.Redirects, otherOps, agIdx)
	if err := n.syncGatewayMapHandle(targetHandle, finalMapRules); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	if targetGW.IP != oldGW.IP {
		if err := n.syncGatewayMapHandle(oldHandle, finalMapRules); err != nil {
			return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the previous gateway allowlist failed. Use Sync now to retry."})
		}
	}
	for _, eh := range extraHandles {
		if err := n.syncGatewayMapHandle(eh, finalMapRules); err != nil {
			return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing a previous gateway allowlist failed. Use Sync now to retry."})
		}
	}

	// 5. Clear this pending op and PendingSync only after AdGuard and all map writes succeeded.
	done := byKey[newKey]
	done.PendingSync = false
	byKey[newKey] = done
	sf.Redirects = mapValues(byKey)
	sf.PendingOps = append(sf.PendingOps[:opIdx], sf.PendingOps[opIdx+1:]...)
	_ = n.saveStoredState(sf)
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

	gwHandle, err := n.openValidatedGatewayMap(gw, true)
	if err != nil {
		return jsonAnswer(409, map[string]string{"error": err.Error()})
	}
	defer gwHandle.Close()

	sf, _, err := n.loadStoredState()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, sf)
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

	// Write-ahead: remove the rule, prune any prior pending op that would
	// recreate it, and record delete intent BEFORE calling AdGuard.
	now := n.host.Now().UTC()
	sf.Redirects = next
	sf.PendingOps = prunePendingOpsForKey(sf.PendingOps, key, true)
	delOp := pendingRedirectOp{
		Kind:         "delete",
		OldDomain:    dom,
		OldGatewayIP: gw.IP,
		CreatedAt:    now,
	}
	opIdx := len(sf.PendingOps)
	sf.PendingOps = append(sf.PendingOps, delOp)
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state: " + err.Error()})
	}

	if err := n.ensureAdguardAbsent(ctx, dom, gw.IP, agIdx); err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}
	otherOps := append(append([]pendingRedirectOp(nil), sf.PendingOps[:opIdx]...), sf.PendingOps[opIdx+1:]...)
	if err := n.syncGatewayMapHandle(gwHandle, preserveLivePendingSources(next, otherOps, agIdx)); err != nil {
		return jsonAnswer(502, map[string]string{"error": "AdGuard updated, but writing the SNI proxy allowlist failed. Use Sync now to retry."})
	}
	sf.PendingOps = append(sf.PendingOps[:opIdx], sf.PendingOps[opIdx+1:]...)
	_ = n.saveStoredState(sf)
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

	// Open and validate every configured gateway handle once and hold them open
	// through staging, DNS reconciliation, and finalization.
	handles := make(map[string]*gatewayMapHandle, len(n.redirectGateways))
	defer func() {
		for _, h := range handles {
			h.Close()
		}
	}()
	for _, gw := range n.redirectGateways {
		h, err := n.openValidatedGatewayMap(gw, true)
		if err != nil {
			return jsonAnswer(409, map[string]string{"error": err.Error()})
		}
		handles[gw.IP] = h
	}

	sf, _, err := n.loadStoredState()
	if err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not read saved redirects"})
	}
	merged, agIdx, err := n.mergeExistingFromAdguard(ctx, sf)
	if err != nil {
		return jsonAnswer(502, map[string]string{"error": err.Error()})
	}

	gwSet := make(map[string]bool, len(n.redirectGateways))
	for _, gw := range n.redirectGateways {
		gwSet[gw.IP] = true
	}

	// 1. Stage all gateway allowlists BEFORE publishing any DNS rewrite so
	// traffic is never sent to a gateway whose domains.map omits the domain.
	// Also keep any currently-live old sources during the DNS transition.
	staged := make([]storedRedirect, 0, len(merged)+len(sf.PendingOps)*2)
	for _, s := range merged {
		if gwSet[s.GatewayIP] {
			staged = append(staged, s)
		}
	}
	for _, op := range sf.PendingOps {
		if op.NewDomain != "" && op.NewGatewayIP != "" && op.Enabled && gwSet[op.NewGatewayIP] && !pendingMoveHasConflict(op, agIdx, gwSet) {
			staged = append(staged, storedRedirect{Domain: op.NewDomain, GatewayIP: op.NewGatewayIP, Enabled: true})
		}
	}
	staged = preserveLivePendingSources(staged, sf.PendingOps, agIdx)
	for _, gw := range n.redirectGateways {
		if err := n.syncGatewayMapHandle(handles[gw.IP], staged); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not stage SNI proxy allowlist for " + gw.Name + ": " + err.Error()})
		}
	}

	// 2. Reconcile any pending operations in order, checking retired gateways
	// and destination conflicts BEFORE writing DNS, and preserving all
	// uncompleted journal entries if an operation fails or is deferred.
	deferredOps := []pendingRedirectOp{}
	deferredKeys := map[string]bool{}
	hadPendingOps := len(sf.PendingOps) > 0
	for i, op := range sf.PendingOps {
		// If a move's destination gateway was retired, do not delete the working
		// source or discard the journal entry.
		if op.NewDomain != "" && op.NewGatewayIP != "" && !gwSet[op.NewGatewayIP] {
			deferredOps = append(deferredOps, op)
			deferredKeys[op.NewDomain+"|"+op.NewGatewayIP] = true
			continue
		}
		// Skip moves whose destination was claimed by another rewrite (including
		// a retired source gateway that still answers) so we never publish a
		// duplicate or delete the working source.
		if pendingMoveHasConflict(op, agIdx, gwSet) {
			deferredOps = append(deferredOps, op)
			if op.NewDomain != "" && op.NewGatewayIP != "" {
				deferredKeys[op.NewDomain+"|"+op.NewGatewayIP] = true
			}
			continue
		}
		if op.NewDomain != "" && op.NewGatewayIP != "" && op.Enabled {
			if err := n.ensureAdguardEnabled(ctx, op.NewDomain, op.NewGatewayIP, agIdx); err != nil {
				sf.PendingOps = append(append([]pendingRedirectOp(nil), deferredOps...), sf.PendingOps[i:]...)
				_ = n.saveStoredState(sf)
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		}
		for _, okKey := range op.oldKeys() {
			if !gwSet[okKey.GatewayIP] {
				continue
			}
			if err := n.ensureAdguardAbsent(ctx, okKey.Domain, okKey.GatewayIP, agIdx); err != nil {
				sf.PendingOps = append(append([]pendingRedirectOp(nil), deferredOps...), sf.PendingOps[i:]...)
				_ = n.saveStoredState(sf)
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		}
	}

	// Re-fetch live AdGuard list after pending-op cleanup so conflict checks are fresh.
	if hadPendingOps {
		rewrites, err := n.adguardRewrites(ctx)
		if err != nil {
			return jsonAnswer(502, map[string]string{"error": err.Error()})
		}
		agIdx = indexAdguardRewrites(rewrites)
	}

	// 3. Reconcile every stored redirect rule on currently configured gateways
	// against AdGuard (never recreate DNS for retired/removed gateways).
	// Conflicts only block enabling; pausing/removing our own managed answer
	// always runs so an unrelated answer cannot keep our paused rewrite live.
	for i := range merged {
		s := &merged[i]
		if !gwSet[s.GatewayIP] {
			continue
		}
		if deferredKeys[s.Domain+"|"+s.GatewayIP] {
			continue
		}
		if s.Enabled {
			_, _, conflict, _ := agIdx.classify(s.Domain, s.GatewayIP)
			if conflict {
				continue
			}
			if err := n.ensureAdguardEnabled(ctx, s.Domain, s.GatewayIP, agIdx); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		} else {
			if err := n.ensureAdguardAbsent(ctx, s.Domain, s.GatewayIP, agIdx); err != nil {
				return jsonAnswer(502, map[string]string{"error": err.Error()})
			}
		}
	}

	// 4. Finalize all gateway allowlists via the already-open handles BEFORE
	// clearing PendingOps / PendingSync, preserving any deferred ops' live sources.
	finalRules := preserveLivePendingSources(merged, deferredOps, agIdx)
	for _, gw := range n.redirectGateways {
		if err := n.syncGatewayMapHandle(handles[gw.IP], finalRules); err != nil {
			return jsonAnswer(502, map[string]string{"error": "Could not write SNI proxy allowlist for " + gw.Name + ": " + err.Error()})
		}
	}

	// 5. All AdGuard and allowlist writes succeeded: clear PendingSync on
	// reconciled configured-gateway rules and keep any deferred conflict ops.
	for i := range merged {
		key := merged[i].Domain + "|" + merged[i].GatewayIP
		if gwSet[merged[i].GatewayIP] && !deferredKeys[key] {
			merged[i].PendingSync = false
		}
	}
	sf.Redirects = merged
	sf.PendingOps = deferredOps
	if err := n.saveStoredState(sf); err != nil {
		return jsonAnswer(500, map[string]string{"error": "Could not save redirect state"})
	}
	return jsonAnswer(200, n.redirectsLocked(ctx))
}
