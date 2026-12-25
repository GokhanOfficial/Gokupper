// Package registry asks container registries whether an image can still be pulled. It uses no
// credentials on purpose: after a disaster there may be none, so only what a registry offers to
// everybody counts. Every doubt is an error.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	dockerHub      = "docker.io"
	requestTimeout = 10 * time.Second
	// totalTimeout bounds all requests of one Client, so that a slow registry cannot hold up a backup.
	totalTimeout = time.Minute
)

var digestRe = regexp.MustCompile(`^[a-z0-9]+:[0-9a-f]+$`)

// Ref is a parsed image name.
type Ref struct {
	Repo   string // with the registry: docker.io/library/nginx
	Tag    string
	Digest string
}

// Parse normalizes an image name like Docker does: "nginx" is docker.io/library/nginx:latest.
func Parse(name string) (Ref, error) {
	var r Ref
	rest, digest, hasDigest := strings.Cut(name, "@")
	if hasDigest {
		if !digestRe.MatchString(digest) {
			return r, fmt.Errorf("invalid digest in image name %q", name)
		}
		r.Digest = digest
	}
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		rest, r.Tag = rest[:i], rest[i+1:]
	}
	if rest == "" || strings.ContainsAny(rest, " \t\n?#%") || strings.HasPrefix(name, "sha256:") {
		return Ref{}, fmt.Errorf("invalid image name %q", name)
	}
	host, path, ok := strings.Cut(rest, "/")
	if !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		host, path = dockerHub, rest
	}
	if host == "index.docker.io" {
		host = dockerHub
	}
	if host == dockerHub && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	r.Repo = host + "/" + path
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// Client looks up images. It is not safe for concurrent use.
type Client struct {
	HTTP *http.Client // nil uses a default client
	// CheckHost rejects registries that would be lost together with this host; nil uses a check of
	// the addresses.
	CheckHost func(ctx context.Context, host string) error

	deadline time.Time
	down     map[string]error // registries that could not be reached, not asked again
	tokens   map[string]string
}

// Digest returns the digest that a registry has for an image name (with a tag or a digest).
func (c *Client) Digest(ctx context.Context, name string) (string, error) {
	ref, err := Parse(name)
	if err != nil {
		return "", err
	}
	host, repo, _ := strings.Cut(ref.Repo, "/")
	if err := c.down[host]; err != nil {
		return "", err
	}
	if c.deadline.IsZero() {
		c.deadline = time.Now().Add(totalTimeout)
	}
	ctx, cancel := context.WithDeadline(ctx, c.deadline)
	defer cancel()
	unreachable := func(err error) (string, error) {
		if c.down == nil {
			c.down = map[string]error{}
		}
		c.down[host] = fmt.Errorf("registry %s: %w", host, err)
		return "", c.down[host]
	}
	checkHost := c.CheckHost
	if checkHost == nil {
		checkHost = publicHost
	}
	if err := checkHost(ctx, host); err != nil {
		return unreachable(err)
	}
	api := host
	if host == dockerHub {
		api = "registry-1.docker.io"
	}
	target := "https://" + api + "/v2/" + repo + "/manifests/"
	if ref.Digest != "" {
		target += ref.Digest
	} else {
		target += url.PathEscape(ref.Tag)
	}
	resp, err := c.head(ctx, target, c.tokens[ref.Repo])
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode == http.StatusUnauthorized && c.tokens[ref.Repo] == "" {
		token, err := c.token(ctx, resp.Header.Get("WWW-Authenticate"))
		if err != nil {
			return "", fmt.Errorf("%s needs a login: %w", ref.Repo, err)
		}
		if c.tokens == nil {
			c.tokens = map[string]string{}
		}
		c.tokens[ref.Repo] = token
		if resp, err = c.head(ctx, target, token); err != nil {
			return unreachable(err)
		}
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", fmt.Errorf("%s no longer exists in its registry", name)
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", fmt.Errorf("%s does not exist or needs a login", name)
	default:
		return unreachable(fmt.Errorf("HTTP status %s", resp.Status))
	}
	got := resp.Header.Get("Docker-Content-Digest")
	if !digestRe.MatchString(got) || (ref.Digest != "" && got != ref.Digest) {
		return "", fmt.Errorf("%s: the registry did not confirm the digest", name)
	}
	return got, nil
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: requestTimeout}
}

// head requests a manifest. Unlike GET, it does not count against the pull limit of Docker Hub.
func (c *Client) head(ctx context.Context, target, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gokupper")
	for _, t := range []string{
		"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
	} {
		req.Header.Add("Accept", t)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return resp, nil
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// token gets the token that a registry gives to anonymous clients.
func (c *Client) token(ctx context.Context, challenge string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", errors.New("no anonymous access")
	}
	var realm string
	q := url.Values{}
	for _, m := range challengeRe.FindAllStringSubmatch(params, -1) {
		switch m[1] {
		case "realm":
			realm = m[2]
		case "service", "scope":
			q.Set(m[1], m[2])
		}
	}
	u, err := url.Parse(realm)
	if err != nil || u.Scheme != "https" {
		return "", errors.New("no usable token service")
	}
	for k, v := range u.Query() {
		q[k] = v
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "gokupper")
	resp, err := c.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token service: HTTP status %s", resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", fmt.Errorf("token service: %w", err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", errors.New("token service: no token")
	}
	return t.Token, nil
}

// sharedAddresses (RFC 6598) are used by carrier-grade NAT and by overlay networks.
var sharedAddresses = &net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

// publicHost rejects a registry on this host or in its private network: it can be lost in the same
// disaster as the images.
func publicHost(ctx context.Context, host string) error {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if name == dockerHub {
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, strings.Trim(name, "[]"))
	if err != nil {
		return err
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if !ip.IP.IsGlobalUnicast() || ip.IP.IsPrivate() || sharedAddresses.Contains(ip.IP) {
			return errors.New("it runs on this host or in a private network")
		}
		for _, a := range own {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip.IP) {
				return errors.New("it runs on this host")
			}
		}
	}
	return nil
}
