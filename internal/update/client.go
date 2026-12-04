package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gokupper/internal/sysutil"
)

const (
	// DefaultAPIBase is the GitHub REST API endpoint.
	DefaultAPIBase = "https://api.github.com"
	// DefaultMaxAssetBytes bounds a single downloaded binary (64 MiB).
	DefaultMaxAssetBytes int64 = 64 << 20
	// MaxChecksumBytes bounds the SHA256SUMS document (256 KiB).
	MaxChecksumBytes int64 = 256 << 10

	maxAPIResponseBytes int64 = 8 << 20
	maxRedirects              = 5
	checksumsAssetName        = "SHA256SUMS"
	apiVersionHeader          = "2022-11-28"
)

// BuildVersion is the agent version used in the default User-Agent. A release
// build may override it with -ldflags "-X gokupper/internal/update.BuildVersion=1.2.3".
var BuildVersion = "dev"

var (
	// ErrUntrustedRedirect rejects a redirect hop that leaves HTTPS or an allowed host.
	ErrUntrustedRedirect = errors.New("untrusted redirect")
	// ErrChecksumEntry reports a missing, duplicate or malformed SHA256SUMS entry.
	ErrChecksumEntry = errors.New("checksum entry")
	// ErrAssetTooLarge reports an asset that exceeds the configured download budget.
	ErrAssetTooLarge = errors.New("asset too large")
	// ErrUnsupportedPlatform reports a GOOS/GOARCH the updater cannot install.
	ErrUnsupportedPlatform = errors.New("unsupported platform")
	// ErrInvalidRepo reports a repository that is not "owner/name".
	ErrInvalidRepo = errors.New("invalid repository")
	// ErrInvalidChannel reports an unknown release channel.
	ErrInvalidChannel = errors.New("invalid channel")
	// ErrReleaseNotFound reports that no usable release matched the request.
	ErrReleaseNotFound = errors.New("release not found")
)

var repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// ValidateRepo enforces the strict "owner/name" shape used in API paths.
func ValidateRepo(repo string) error {
	if !repoRe.MatchString(repo) {
		return fmt.Errorf("%w: %q (want \"owner/name\")", ErrInvalidRepo, repo)
	}
	for _, part := range strings.Split(repo, "/") {
		if part == "." || part == ".." {
			return fmt.Errorf("%w: %q (want \"owner/name\")", ErrInvalidRepo, repo)
		}
	}
	return nil
}

// Release is the subset of the GitHub release object the updater needs.
type Release struct {
	TagName    string  `json:"tag_name"`
	Name       string  `json:"name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	HTMLURL    string  `json:"html_url"`
	Assets     []Asset `json:"assets"`
}

// Asset is one downloadable file attached to a release.
type Asset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	URL                string `json:"url"`
}

// StatusError is an actionable, redacted GitHub HTTP error.
type StatusError struct {
	StatusCode int
	Message    string
}

func (e *StatusError) Error() string { return e.Message }

// IsNotFound reports whether err is a GitHub 404.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
}

// Client talks to the GitHub Releases API and to release asset hosts.
type Client struct {
	// APIBase is the REST endpoint; DefaultAPIBase unless overridden (tests).
	APIBase string
	// RequireTLS rejects any non-HTTPS hop, including redirects.
	RequireTLS bool
	// AllowedHosts lists hosts (exact, or wildcard "*.suffix") a request may reach.
	AllowedHosts []string
	// Token is a GitHub token; it is only ever sent to the API host.
	Token string
	// UserAgent is sent on every request.
	UserAgent string
	// MaxAssetBytes bounds a downloaded binary; DefaultMaxAssetBytes when zero.
	MaxAssetBytes int64
	// HTTP is used for every request. A nil value means a 60s-timeout client.
	HTTP *http.Client
}

var defaultAllowedHosts = []string{"github.com", "api.github.com", "*.githubusercontent.com"}

// NewClient returns a client with the production defaults.
func NewClient() *Client {
	return &Client{
		APIBase:       DefaultAPIBase,
		RequireTLS:    true,
		AllowedHosts:  append([]string(nil), defaultAllowedHosts...),
		UserAgent:     "gokupper/" + BuildVersion,
		MaxAssetBytes: DefaultMaxAssetBytes,
		HTTP:          &http.Client{Timeout: 60 * time.Second},
	}
}

func (c *Client) apiBase() string {
	if c == nil || c.APIBase == "" {
		return DefaultAPIBase
	}
	return strings.TrimRight(c.APIBase, "/")
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (c *Client) userAgent() string {
	if c != nil && c.UserAgent != "" {
		return c.UserAgent
	}
	return "gokupper/" + BuildVersion
}

// hopTransport enforces the redirect/host policy and the token scope on every
// single request, including each redirect hop the http.Client makes.
type hopTransport struct {
	c    *Client
	base http.RoundTripper
}

func (t *hopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("%w: request without url", ErrUntrustedRedirect)
	}
	if err := t.c.checkHop(req.URL); err != nil {
		return nil, err
	}
	r := req.Clone(req.Context())
	r.Header = req.Header.Clone()
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	if r.Header.Get("User-Agent") == "" {
		r.Header.Set("User-Agent", t.c.userAgent())
	}
	if t.c.tokenAllowed(req.URL) && t.c.Token != "" {
		r.Header.Set("Authorization", "Bearer "+t.c.Token)
	} else {
		// Never leak the API credential to a CDN or any other host.
		r.Header.Del("Authorization")
	}
	return t.base.RoundTrip(r)
}

// do sends req through the hop-checking transport and a bounded redirect policy.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	hc := *c.httpClient()
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = &hopTransport{c: c, base: base}
	hc.CheckRedirect = c.checkRedirect
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, ErrUntrustedRedirect) {
			return nil, err
		}
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("github request failed: %s", sysutil.Redact(err.Error()))
	}
	return resp, nil
}

func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return fmt.Errorf("%w: more than %d redirects", ErrUntrustedRedirect, maxRedirects)
	}
	return c.checkHop(req.URL)
}

// checkHop validates scheme and host for one request URL.
func (c *Client) checkHop(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: request without url", ErrUntrustedRedirect)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q", ErrUntrustedRedirect, u.Scheme)
	}
	if c.RequireTLS && scheme != "https" {
		return fmt.Errorf("%w: refusing plain http %q", ErrUntrustedRedirect, u.Redacted())
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: %q has no host", ErrUntrustedRedirect, u.Redacted())
	}
	if !c.hostAllowed(host) {
		return fmt.Errorf("%w: host %q is not allowed", ErrUntrustedRedirect, host)
	}
	return nil
}

func (c *Client) hostAllowed(host string) bool {
	if host == apiHost(c.apiBase()) {
		return true
	}
	hosts := defaultAllowedHosts
	if c != nil && len(c.AllowedHosts) > 0 {
		hosts = c.AllowedHosts
	}
	for _, pat := range hosts {
		p := strings.ToLower(strings.TrimSpace(pat))
		switch {
		case p == "":
			continue
		case strings.HasPrefix(p, "*."):
			// Wildcards match subdomains only: "*.githubusercontent.com" does not
			// allow the bare "githubusercontent.com".
			if strings.HasSuffix(host, p[1:]) {
				return true
			}
		case host == p:
			return true
		}
	}
	return false
}

// tokenAllowed scopes the credential to the API endpoint only. It compares the
// full host:port so a redirect to any other listener, port or CDN never sees it.
func (c *Client) tokenAllowed(u *url.URL) bool {
	if c == nil || c.Token == "" || u == nil {
		return false
	}
	if base, err := url.Parse(c.apiBase()); err == nil && hostPort(base) == hostPort(u) {
		return true
	}
	switch strings.ToLower(u.Hostname()) {
	case "github.com", "api.github.com":
		return true
	}
	return false
}

// hostPort normalizes a URL authority to host:port with scheme default ports.
func hostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

func apiHost(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func (c *Client) getJSON(ctx context.Context, what, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase()+path, nil)
	if err != nil {
		return fmt.Errorf("build %s request: %w", what, err)
	}
	req.Header.Set("User-Agent", c.userAgent())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersionHeader)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return c.statusError(resp, what)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return fmt.Errorf("read %s response: %w", what, err)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("decode %s response: %w", what, err)
	}
	return nil
}

// statusError maps a non-200 API response to an actionable, redacted error.
func (c *Client) statusError(resp *http.Response, what string) error {
	h := resp.Header
	hint := "set GITHUB_TOKEN to authenticate"
	var msg string
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		msg = fmt.Sprintf("GitHub token rejected (401) for %s: the token is invalid or expired; %s", what, hint)
	case http.StatusForbidden:
		if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
			reset := strings.TrimSpace(h.Get("X-RateLimit-Reset"))
			when := reset
			if secs, err := strconv.ParseInt(reset, 10, 64); err == nil {
				when = time.Unix(secs, 0).UTC().Format(time.RFC3339)
			}
			msg = fmt.Sprintf("GitHub API rate limit exhausted (403) for %s: limit resets at %s; %s to raise the limit", what, when, hint)
		} else {
			msg = fmt.Sprintf("GitHub API forbidden (403) for %s: the token lacks access; %s", what, hint)
		}
	case http.StatusNotFound:
		msg = fmt.Sprintf("GitHub release lookup failed (404) for %s: check the repository name and that the release/tag is published; for a private repository %s", what, hint)
	case http.StatusTooManyRequests:
		if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
			msg = fmt.Sprintf("GitHub API rate limited (429) for %s: retry after %s seconds; %s", what, ra, hint)
		} else {
			msg = fmt.Sprintf("GitHub API rate limited (429) for %s: %s", what, hint)
		}
	default:
		msg = fmt.Sprintf("GitHub API returned HTTP %d for %s", resp.StatusCode, what)
	}
	return &StatusError{StatusCode: resp.StatusCode, Message: sysutil.Redact(msg)}
}

// Latest resolves the newest release for a channel. With channel "" or "stable"
// it uses /releases/latest; with "prerelease" (or allowPrerelease) it scans the
// release list and picks the highest valid SemVer non-draft entry.
func (c *Client) Latest(ctx context.Context, repo, channel string, allowPrerelease bool) (*Release, error) {
	if err := ValidateRepo(repo); err != nil {
		return nil, err
	}
	switch channel {
	case "", "stable", "prerelease":
	default:
		return nil, fmt.Errorf("%w: %q (want \"\", \"stable\" or \"prerelease\")", ErrInvalidChannel, channel)
	}
	if channel == "prerelease" || allowPrerelease {
		return c.latestPre(ctx, repo)
	}
	var rel Release
	if err := c.getJSON(ctx, "latest release of "+repo, "/repos/"+repo+"/releases/latest", &rel); err != nil {
		return nil, err
	}
	if rel.Draft || rel.Prerelease {
		return nil, fmt.Errorf("%w: latest release %q of %s is a draft or prerelease", ErrReleaseNotFound, rel.TagName, repo)
	}
	return &rel, nil
}

func (c *Client) latestPre(ctx context.Context, repo string) (*Release, error) {
	var list []Release
	if err := c.getJSON(ctx, "releases of "+repo, "/repos/"+repo+"/releases?per_page=30", &list); err != nil {
		return nil, err
	}
	var best *Release
	var bestV Version
	for i := range list {
		rel := &list[i]
		if rel.Draft {
			continue
		}
		v, err := Parse(rel.TagName)
		if err != nil {
			continue
		}
		if best == nil || v.Compare(bestV) > 0 {
			best, bestV = rel, v
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: %s has no published release with a valid semver tag", ErrReleaseNotFound, repo)
	}
	return best, nil
}

// ByTag resolves one release by tag, retrying with a "v" prefix when the caller
// passed the bare version and the tag was not found.
func (c *Client) ByTag(ctx context.Context, repo, tag string) (*Release, error) {
	if err := ValidateRepo(repo); err != nil {
		return nil, err
	}
	if strings.TrimSpace(tag) == "" {
		return nil, fmt.Errorf("%w: empty tag for %s", ErrReleaseNotFound, repo)
	}
	tags := []string{tag}
	if !strings.HasPrefix(tag, "v") {
		tags = append(tags, "v"+tag)
	}
	var lastErr error
	for _, tg := range tags {
		var rel Release
		err := c.getJSON(ctx, fmt.Sprintf("release %q of %s", tg, repo), "/repos/"+repo+"/releases/tags/"+url.PathEscape(tg), &rel)
		if err == nil {
			if rel.Draft {
				return nil, fmt.Errorf("%w: release %q of %s is a draft", ErrReleaseNotFound, tg, repo)
			}
			return &rel, nil
		}
		lastErr = err
		if !IsNotFound(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// SelectAssets picks the platform binary and the checksum manifest from the same
// release. Only linux/amd64 and linux/arm64 are supported.
func SelectAssets(rel *Release, goos, goarch string) (binary Asset, checksums Asset, err error) {
	if rel == nil {
		return Asset{}, Asset{}, fmt.Errorf("%w: no release", ErrReleaseNotFound)
	}
	if goos != "linux" {
		return Asset{}, Asset{}, fmt.Errorf("%w: %s/%s (gokupper only ships linux binaries)", ErrUnsupportedPlatform, goos, goarch)
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return Asset{}, Asset{}, fmt.Errorf("%w: linux/%s (supported: linux/amd64, linux/arm64)", ErrUnsupportedPlatform, goarch)
	}

	wantBinary := "gokupper-linux-" + goarch
	binCount, sumsCount := 0, 0
	for _, a := range rel.Assets {
		switch a.Name {
		case wantBinary:
			binCount++
			binary = a
		case checksumsAssetName:
			sumsCount++
			checksums = a
		}
	}
	if binCount != 1 {
		return Asset{}, Asset{}, fmt.Errorf("%w: release %q has %d assets named %q, want exactly 1", ErrReleaseNotFound, rel.TagName, binCount, wantBinary)
	}
	if sumsCount != 1 {
		return Asset{}, Asset{}, fmt.Errorf("%w: release %q has %d assets named %q, want exactly 1", ErrReleaseNotFound, rel.TagName, sumsCount, checksumsAssetName)
	}
	switch {
	case binary.Size < 0:
		return Asset{}, Asset{}, fmt.Errorf("%w: %q reports a negative size", ErrAssetTooLarge, binary.Name)
	case binary.Size > DefaultMaxAssetBytes:
		return Asset{}, Asset{}, fmt.Errorf("%w: %q is %d bytes (limit %d)", ErrAssetTooLarge, binary.Name, binary.Size, DefaultMaxAssetBytes)
	}
	return binary, checksums, nil
}

// ParseSHA256SUMS returns the single sha256 digest recorded for assetName.
func ParseSHA256SUMS(data []byte, assetName string) (string, error) {
	if assetName == "" {
		return "", fmt.Errorf("%w: empty asset name", ErrChecksumEntry)
	}
	var found []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		digest := fields[0]
		name := strings.TrimPrefix(fields[1], "*")
		if len(digest) != 64 || !isLowerHex(digest) {
			continue
		}
		if name != assetName {
			continue
		}
		found = append(found, strings.ToLower(digest))
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("%w: %s has no entry for %q", ErrChecksumEntry, checksumsAssetName, assetName)
	default:
		return "", fmt.Errorf("%w: %s has %d entries for %q, want exactly 1", ErrChecksumEntry, checksumsAssetName, len(found), assetName)
	}
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return len(s) > 0
}

// openAsset starts a streaming download of one asset and validates the status.
func (c *Client) openAsset(ctx context.Context, a Asset) (io.ReadCloser, error) {
	target := a.BrowserDownloadURL
	if target == "" {
		target = a.URL
	}
	if target == "" {
		return nil, fmt.Errorf("asset %q has no download url", a.Name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("build download request for %q: %w", a.Name, err)
	}
	req.Header.Set("User-Agent", c.userAgent())
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, c.statusError(resp, "asset "+a.Name)
	}
	return resp.Body, nil
}

// downloadAsset streams an asset into dst (io.Discard for verification only),
// enforcing max bytes, and returns its sha256 and size.
func (c *Client) downloadAsset(ctx context.Context, a Asset, dst io.Writer, max int64) (string, int64, error) {
	if max <= 0 {
		max = c.maxBytes()
	}
	body, err := c.openAsset(ctx, a)
	if err != nil {
		return "", 0, err
	}
	defer body.Close()
	if dst == nil {
		dst = io.Discard
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(body, max+1))
	if err != nil {
		return "", n, fmt.Errorf("download %q: %w", a.Name, err)
	}
	if n > max {
		return "", n, fmt.Errorf("%w: %q exceeds %d bytes", ErrAssetTooLarge, a.Name, max)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (c *Client) maxBytes() int64 {
	if c != nil && c.MaxAssetBytes > 0 {
		return c.MaxAssetBytes
	}
	return DefaultMaxAssetBytes
}

// fetchChecksums downloads the SHA256SUMS asset with a tight size bound.
func (c *Client) fetchChecksums(ctx context.Context, sums Asset) ([]byte, error) {
	var buf strings.Builder
	if _, _, err := c.downloadAsset(ctx, sums, &buf, MaxChecksumBytes); err != nil {
		return nil, fmt.Errorf("download %s: %w", checksumsAssetName, err)
	}
	return []byte(buf.String()), nil
}

// expectedChecksum downloads SHA256SUMS and returns the digest for assetName.
func (c *Client) expectedChecksum(ctx context.Context, sums Asset, assetName string) (string, error) {
	data, err := c.fetchChecksums(ctx, sums)
	if err != nil {
		return "", err
	}
	return ParseSHA256SUMS(data, assetName)
}
