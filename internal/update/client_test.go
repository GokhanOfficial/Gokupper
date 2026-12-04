package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder captures request headers from handler goroutines without racing.
type recorder struct {
	mu   sync.Mutex
	reqs []recorded
}

type recorded struct {
	method string
	path   string
	header http.Header
}

func (r *recorder) add(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, recorded{method: req.Method, path: req.URL.Path, header: req.Header.Clone()})
}

func (r *recorder) first() (recorded, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reqs) == 0 {
		return recorded{}, false
	}
	return r.reqs[0], true
}

func (r *recorder) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.reqs))
	for _, q := range r.reqs {
		out = append(out, q.path)
	}
	return out
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

// testClient returns a client pointed at an httptest server over plain HTTP.
func testClient(t *testing.T, base string, hosts ...string) *Client {
	t.Helper()
	if len(hosts) == 0 {
		hosts = []string{"127.0.0.1", "localhost"}
	}
	return &Client{
		APIBase:       base,
		RequireTLS:    false,
		AllowedHosts:  hosts,
		UserAgent:     "gokupper/test",
		MaxAssetBytes: DefaultMaxAssetBytes,
		HTTP:          &http.Client{Timeout: 10 * time.Second},
	}
}

func sampleRelease(tag string) string {
	return `{"tag_name":"` + tag + `","name":"` + tag + `","draft":false,"prerelease":false,` +
		`"html_url":"https://github.com/acme/gokupper/releases/tag/` + tag + `",` +
		`"assets":[{"name":"gokupper-linux-amd64","size":42,"browser_download_url":"https://example/dl/amd64","url":"https://api/dl/1"},` +
		`{"name":"SHA256SUMS","size":90,"browser_download_url":"https://example/dl/sums","url":"https://api/dl/2"}]}`
}

func TestLatestStable(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		io.WriteString(w, sampleRelease("v1.2.3"))
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	rel, err := c.Latest(context.Background(), "acme/gokupper", "", false)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if rel.TagName != "v1.2.3" || len(rel.Assets) != 2 || rel.Assets[0].Size != 42 {
		t.Fatalf("unexpected release: %+v", rel)
	}
	got, ok := rec.first()
	if !ok {
		t.Fatal("no request recorded")
	}
	if got.path != "/repos/acme/gokupper/releases/latest" {
		t.Errorf("path = %q, want /repos/acme/gokupper/releases/latest", got.path)
	}
	if ua := got.header.Get("User-Agent"); ua != "gokupper/test" {
		t.Errorf("User-Agent = %q, want gokupper/test", ua)
	}
	if acc := got.header.Get("Accept"); acc != "application/vnd.github+json" {
		t.Errorf("Accept = %q, want application/vnd.github+json", acc)
	}
	if ver := got.header.Get("X-GitHub-Api-Version"); ver != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q, want 2022-11-28", ver)
	}
	if auth := got.header.Get("Authorization"); auth != "" {
		t.Errorf("Authorization = %q, want empty without a token", auth)
	}
}

func TestLatestStableRejectsPrereleaseOrDraft(t *testing.T) {
	for _, body := range []string{
		`{"tag_name":"v2.0.0-rc.1","prerelease":true}`,
		`{"tag_name":"v2.0.0","draft":true}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, body)
		}))
		c := testClient(t, srv.URL)
		if _, err := c.Latest(context.Background(), "acme/gokupper", "stable", false); err == nil {
			t.Errorf("Latest accepted %s, want error", body)
		} else if !errors.Is(err, ErrReleaseNotFound) {
			t.Errorf("Latest(%s) error = %v, want ErrReleaseNotFound", body, err)
		}
		srv.Close()
	}
}

func TestLatestPrereleasePicksHighestSemver(t *testing.T) {
	list := `[
		{"tag_name":"v1.0.0","draft":false,"prerelease":false},
		{"tag_name":"v1.4.0","draft":true,"prerelease":false},
		{"tag_name":"v1.2.0-rc.1","draft":false,"prerelease":true},
		{"tag_name":"not-a-version","draft":false,"prerelease":false},
		{"tag_name":"v1.3.0","draft":false,"prerelease":false},
		{"tag_name":"v1.2.0-rc.2","draft":false,"prerelease":true}
	]`
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		io.WriteString(w, list)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		channel string
		allow   bool
	}{
		{channel: "prerelease"},
		{channel: "", allow: true},
	} {
		c := testClient(t, srv.URL)
		rel, err := c.Latest(context.Background(), "acme/gokupper", tc.channel, tc.allow)
		if err != nil {
			t.Fatalf("Latest(%q,%v): %v", tc.channel, tc.allow, err)
		}
		if rel.TagName != "v1.3.0" {
			t.Errorf("Latest(%q,%v) picked %q, want v1.3.0", tc.channel, tc.allow, rel.TagName)
		}
		if p := rec.paths()[0]; p != "/repos/acme/gokupper/releases" {
			t.Errorf("path = %q, want /repos/acme/gokupper/releases", p)
		}
	}
}

func TestLatestPrereleaseNoUsableRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"tag_name":"dev-abc123"},{"tag_name":"v9.9.9","draft":true},{"tag_name":"nightly"}]`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if _, err := c.Latest(context.Background(), "acme/gokupper", "prerelease", false); !errors.Is(err, ErrReleaseNotFound) {
		t.Fatalf("error = %v, want ErrReleaseNotFound", err)
	}
}

func TestLatestInvalidChannelAndRepo(t *testing.T) {
	c := NewClient()
	if _, err := c.Latest(context.Background(), "acme/gokupper", "beta", false); !errors.Is(err, ErrInvalidChannel) {
		t.Errorf("channel error = %v, want ErrInvalidChannel", err)
	}
	if _, err := c.Latest(context.Background(), "acme", "", false); !errors.Is(err, ErrInvalidRepo) {
		t.Errorf("repo error = %v, want ErrInvalidRepo", err)
	}
}

func TestByTagNormalizesVPrefix(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		if strings.HasSuffix(r.URL.Path, "/tags/v1.2.3") {
			io.WriteString(w, sampleRelease("v1.2.3"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	rel, err := c.ByTag(context.Background(), "acme/gokupper", "1.2.3")
	if err != nil {
		t.Fatalf("ByTag: %v", err)
	}
	if rel.TagName != "v1.2.3" {
		t.Fatalf("TagName = %q, want v1.2.3", rel.TagName)
	}
	paths := rec.paths()
	if len(paths) != 2 || !strings.HasSuffix(paths[0], "/tags/1.2.3") || !strings.HasSuffix(paths[1], "/tags/v1.2.3") {
		t.Fatalf("paths = %v, want bare tag then v-prefixed tag", paths)
	}
}

func TestByTagDraftAndMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/v3.0.0") {
			io.WriteString(w, `{"tag_name":"v3.0.0","draft":true}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if _, err := c.ByTag(context.Background(), "acme/gokupper", "v3.0.0"); !errors.Is(err, ErrReleaseNotFound) {
		t.Errorf("draft error = %v, want ErrReleaseNotFound", err)
	}
	if _, err := c.ByTag(context.Background(), "acme/gokupper", "v4.0.0"); !IsNotFound(err) {
		t.Errorf("missing error = %v, want a 404 StatusError", err)
	}
}

func TestStatusErrorMapping(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		headers map[string]string
		want    []string
	}{
		{"401", http.StatusUnauthorized, nil, []string{"401", "GITHUB_TOKEN"}},
		{"403 ratelimit", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1700000000"}, []string{"rate limit", "2023-11-14T22:13:20Z", "GITHUB_TOKEN"}},
		{"403 forbidden", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "42"}, []string{"403", "lacks access"}},
		{"404", http.StatusNotFound, nil, []string{"404", "acme/gokupper", "private", "GITHUB_TOKEN"}},
		{"429", http.StatusTooManyRequests, map[string]string{"Retry-After": "30"}, []string{"429", "30"}},
		{"500", http.StatusInternalServerError, nil, []string{"500"}},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for k, v := range tc.headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(tc.status)
		}))
		c := testClient(t, srv.URL)
		_, err := c.Latest(context.Background(), "acme/gokupper", "", false)
		if err == nil {
			srv.Close()
			t.Fatalf("%s: expected error", tc.name)
		}
		var se *StatusError
		if !errors.As(err, &se) || se.StatusCode != tc.status {
			srv.Close()
			t.Fatalf("%s: error = %v (%T), want StatusError %d", tc.name, err, err, tc.status)
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: message %q missing %q", tc.name, err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "Bearer") {
			t.Errorf("%s: message leaks credentials: %q", tc.name, err.Error())
		}
		srv.Close()
	}
}

func TestRedirectDowngradeRejectedWhenTLSRequired(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sampleRelease("v1.2.3"))
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
	}))
	defer secure.Close()

	c := &Client{
		APIBase:       secure.URL,
		RequireTLS:    true,
		AllowedHosts:  []string{"127.0.0.1"},
		UserAgent:     "gokupper/test",
		MaxAssetBytes: DefaultMaxAssetBytes,
		HTTP:          secure.Client(),
	}
	if _, err := c.Latest(context.Background(), "acme/gokupper", "", false); !errors.Is(err, ErrUntrustedRedirect) {
		t.Fatalf("error = %v, want ErrUntrustedRedirect for https -> http", err)
	}
}

func TestRedirectToUntrustedHostRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.example.com/repos/acme/gokupper/releases/latest", http.StatusFound)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL, "127.0.0.1")
	_, err := c.Latest(context.Background(), "acme/gokupper", "", false)
	if !errors.Is(err, ErrUntrustedRedirect) {
		t.Fatalf("error = %v, want ErrUntrustedRedirect for untrusted host", err)
	}
	if !strings.Contains(err.Error(), "evil.example.com") {
		t.Errorf("error %q should name the rejected host", err)
	}
}

func TestTooManyRedirectsRejected(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/loop", http.StatusFound)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if _, err := c.Latest(context.Background(), "acme/gokupper", "", false); err == nil {
		t.Fatal("expected an error after too many redirects")
	}
}

func TestTokenScopedToAPIHostAndStrippedOnRedirect(t *testing.T) {
	rec := &recorder{}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		io.WriteString(w, sampleRelease("v1.2.3"))
	}))
	defer cdn.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		http.Redirect(w, r, cdn.URL+r.URL.Path, http.StatusFound)
	}))
	defer api.Close()

	c := testClient(t, api.URL)
	c.Token = "s3cret-token"
	if _, err := c.Latest(context.Background(), "acme/gokupper", "", false); err != nil {
		t.Fatalf("Latest: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.reqs) != 2 {
		t.Fatalf("recorded %d requests, want 2 (api then cdn)", len(rec.reqs))
	}
	if got := rec.reqs[0].header.Get("Authorization"); got != "Bearer s3cret-token" {
		t.Errorf("API request Authorization = %q, want Bearer s3cret-token", got)
	}
	if got := rec.reqs[1].header.Get("Authorization"); got != "" {
		t.Errorf("redirected request leaked Authorization = %q, want empty", got)
	}
}

func TestAssetDownloadHashesAndLimits(t *testing.T) {
	payload := bytes.Repeat([]byte("go"), 512)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dl/binary" {
			w.Write(payload)
			return
		}
		if r.URL.Path == "/dl/big" {
			w.Write(bytes.Repeat([]byte("x"), 4096))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)

	sum, n, err := c.downloadAsset(context.Background(), Asset{Name: "binary", BrowserDownloadURL: srv.URL + "/dl/binary"}, io.Discard, 4096)
	if err != nil {
		t.Fatalf("downloadAsset: %v", err)
	}
	want := sha256.Sum256(payload)
	if sum != hex.EncodeToString(want[:]) || n != int64(len(payload)) {
		t.Fatalf("sum=%s n=%d, want %x %d", sum, n, want, len(payload))
	}

	_, n, err = c.downloadAsset(context.Background(), Asset{Name: "big", BrowserDownloadURL: srv.URL + "/dl/big"}, io.Discard, 1024)
	if !errors.Is(err, ErrAssetTooLarge) {
		t.Fatalf("oversized body error = %v, want ErrAssetTooLarge", err)
	}
	if n != 1025 {
		t.Errorf("read %d bytes, want max+1 = 1025", n)
	}
}

func TestOpenAssetErrorMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	_, err := c.openAsset(context.Background(), Asset{Name: "missing", BrowserDownloadURL: srv.URL + "/dl/missing"})
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want a 404 StatusError", err)
	}
}

func TestSelectAssets(t *testing.T) {
	rel := &Release{TagName: "v1.2.3", Assets: []Asset{
		{Name: "gokupper-linux-amd64", Size: 1024},
		{Name: "gokupper-linux-arm64", Size: 1024},
		{Name: "gokupper-linux-amd64.tar.gz", Size: 4096},
		{Name: "SHA256SUMS", Size: 90},
	}}
	bin, sums, err := SelectAssets(rel, "linux", "arm64")
	if err != nil {
		t.Fatalf("SelectAssets: %v", err)
	}
	if bin.Name != "gokupper-linux-arm64" || sums.Name != "SHA256SUMS" {
		t.Fatalf("got %q and %q", bin.Name, sums.Name)
	}

	if _, _, err := SelectAssets(rel, "darwin", "arm64"); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Errorf("darwin error = %v, want ErrUnsupportedPlatform", err)
	}
	if _, _, err := SelectAssets(rel, "linux", "386"); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Errorf("linux/386 error = %v, want ErrUnsupportedPlatform", err)
	}
	if _, _, err := SelectAssets(nil, "linux", "amd64"); err == nil {
		t.Error("nil release should error")
	}

	noSums := &Release{TagName: "v1.2.3", Assets: []Asset{{Name: "gokupper-linux-amd64", Size: 10}}}
	if _, _, err := SelectAssets(noSums, "linux", "amd64"); !errors.Is(err, ErrReleaseNotFound) {
		t.Errorf("missing SHA256SUMS error = %v, want ErrReleaseNotFound", err)
	}

	dupSums := &Release{TagName: "v1.2.3", Assets: []Asset{
		{Name: "gokupper-linux-amd64", Size: 10},
		{Name: "SHA256SUMS", Size: 10},
		{Name: "SHA256SUMS", Size: 11},
	}}
	if _, _, err := SelectAssets(dupSums, "linux", "amd64"); !errors.Is(err, ErrReleaseNotFound) {
		t.Errorf("duplicate SHA256SUMS error = %v, want ErrReleaseNotFound", err)
	}

	big := &Release{TagName: "v1.2.3", Assets: []Asset{
		{Name: "gokupper-linux-amd64", Size: DefaultMaxAssetBytes + 1},
		{Name: "SHA256SUMS", Size: 10},
	}}
	if _, _, err := SelectAssets(big, "linux", "amd64"); !errors.Is(err, ErrAssetTooLarge) {
		t.Errorf("oversized asset error = %v, want ErrAssetTooLarge", err)
	}
}

func TestParseSHA256SUMS(t *testing.T) {
	d1 := strings.Repeat("a", 64)
	d2 := strings.Repeat("b", 64)

	cases := []struct {
		name string
		data string
		want string
		err  error
	}{
		{"double space", d1 + "  gokupper-linux-amd64\n" + d2 + "  SHA256SUMS\n", d1, nil},
		{"star marker", d1 + " *gokupper-linux-amd64\n", d1, nil},
		{"single space", d1 + " gokupper-linux-amd64\n", d1, nil},
		{"crlf", d1 + "  gokupper-linux-amd64\r\n", d1, nil},
		{"blank and comment lines", "\n# checksums\n" + d1 + "  gokupper-linux-amd64\n", d1, nil},
		{"uppercase digest", strings.ToUpper(d1) + "  gokupper-linux-amd64\n", d1, nil},
		{"missing entry", d2 + "  SHA256SUMS\n", "", ErrChecksumEntry},
		{"duplicate entry", d1 + "  gokupper-linux-amd64\n" + d2 + "  gokupper-linux-amd64\n", "", ErrChecksumEntry},
		{"short digest", strings.Repeat("a", 63) + "  gokupper-linux-amd64\n", "", ErrChecksumEntry},
		{"long digest", strings.Repeat("a", 65) + "  gokupper-linux-amd64\n", "", ErrChecksumEntry},
		{"non-hex digest", strings.Repeat("z", 64) + "  gokupper-linux-amd64\n", "", ErrChecksumEntry},
		{"empty document", "", "", ErrChecksumEntry},
	}
	for _, tc := range cases {
		got, err := ParseSHA256SUMS([]byte(tc.data), "gokupper-linux-amd64")
		if tc.err != nil {
			if !errors.Is(err, tc.err) {
				t.Errorf("%s: error = %v, want %v", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if _, err := ParseSHA256SUMS([]byte(d1+"  x\n"), ""); !errors.Is(err, ErrChecksumEntry) {
		t.Errorf("empty asset name error = %v, want ErrChecksumEntry", err)
	}
}

func TestValidateRepo(t *testing.T) {
	valid := []string{"acme/gokupper", "a/b", "Acme_1/Go-kup.per", "a.b/c.d"}
	for _, r := range valid {
		if err := ValidateRepo(r); err != nil {
			t.Errorf("ValidateRepo(%q) = %v, want nil", r, err)
		}
	}
	invalid := []string{"", "acme", "acme/", "/gokupper", "acme/gokupper/extra", "acme gokupper/x", "acme/gokupper\n", "../x", "./y", "a b/c"}
	for _, r := range invalid {
		if err := ValidateRepo(r); err == nil {
			t.Errorf("ValidateRepo(%q) = nil, want error", r)
		}
	}
}

func TestNewClientDefaults(t *testing.T) {
	c := NewClient()
	if c.APIBase != DefaultAPIBase || !c.RequireTLS {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.MaxAssetBytes != DefaultMaxAssetBytes || DefaultMaxAssetBytes != 64<<20 {
		t.Fatalf("MaxAssetBytes = %d", c.MaxAssetBytes)
	}
	if c.HTTP == nil || c.HTTP.Timeout != 60*time.Second {
		t.Fatalf("HTTP = %+v, want 60s timeout", c.HTTP)
	}
	want := []string{"github.com", "api.github.com", "*.githubusercontent.com"}
	if len(c.AllowedHosts) != len(want) {
		t.Fatalf("AllowedHosts = %v, want %v", c.AllowedHosts, want)
	}
	for i := range want {
		if c.AllowedHosts[i] != want[i] {
			t.Fatalf("AllowedHosts[%d] = %q, want %q", i, c.AllowedHosts[i], want[i])
		}
	}
	if !strings.HasPrefix(c.UserAgent, "gokupper/") {
		t.Errorf("UserAgent = %q, want gokupper/<version>", c.UserAgent)
	}
}

func TestHostAllowed(t *testing.T) {
	c := NewClient()
	for _, h := range []string{"github.com", "api.github.com", "objects.githubusercontent.com", "raw.githubusercontent.com"} {
		if !c.hostAllowed(h) {
			t.Errorf("hostAllowed(%q) = false, want true", h)
		}
	}
	for _, h := range []string{"evil.com", "githubusercontent.com", "notgithub.com", "github.com.evil.com", "127.0.0.1"} {
		if c.hostAllowed(h) {
			t.Errorf("hostAllowed(%q) = true, want false", h)
		}
	}
}
