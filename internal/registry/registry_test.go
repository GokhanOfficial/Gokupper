package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestParse(t *testing.T) {
	for name, want := range map[string]Ref{
		"nginx":                           {"docker.io/library/nginx", "latest", ""},
		"nginx:alpine":                    {"docker.io/library/nginx", "alpine", ""},
		"index.docker.io/library/nginx:1": {"docker.io/library/nginx", "1", ""},
		"oryd/kratos:v1":                  {"docker.io/oryd/kratos", "v1", ""},
		"ghcr.io/a/b/c:x":                 {"ghcr.io/a/b/c", "x", ""},
		"localhost/app":                   {"localhost/app", "latest", ""},
		"reg.example:5000/app":            {"reg.example:5000/app", "latest", ""},
		"app@" + digestA:                  {"docker.io/library/app", "", digestA},
		"app:1@" + digestA:                {"docker.io/library/app", "1", digestA},
	} {
		if got, err := Parse(name); err != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v, want %+v", name, got, err, want)
		}
	}
	for _, name := range []string{"", digestA, "app@latest", "a b", "app?x=1"} {
		if got, err := Parse(name); err == nil {
			t.Errorf("Parse(%q) = %+v, want an error", name, got)
		}
	}
}

// fakeRegistry has the public repository pub/app and the private one priv/app.
func fakeRegistry(t *testing.T) (c *Client, host string, requests *[]string) {
	t.Helper()
	requests = new([]string)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.Method+" "+r.URL.Path)
		if u, _, ok := r.BasicAuth(); ok {
			t.Errorf("credentials of %s were sent", u)
		}
		if r.URL.Path == "/token" {
			if strings.Contains(r.URL.Query().Get("scope"), "priv/") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Write([]byte(`{"token":"anonymous"}`))
			return
		}
		repo, ref, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
		if r.Header.Get("Authorization") != "Bearer anonymous" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:`+repo+`:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch ref {
		case "limited":
			w.WriteHeader(http.StatusTooManyRequests)
		case "1", digestA:
			w.Header().Set("Docker-Content-Digest", digestA)
		case "odd":
		case "wrong", digestB:
			w.Header().Set("Docker-Content-Digest", digestA)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return &Client{HTTP: srv.Client(), CheckHost: func(context.Context, string) error { return nil }}, strings.TrimPrefix(srv.URL, "https://"), requests
}

func TestDigestOfAPublicImage(t *testing.T) {
	c, host, requests := fakeRegistry(t)
	for _, ref := range []string{":1", "@" + digestA} {
		if got, err := c.Digest(context.Background(), host+"/pub/app"+ref); err != nil || got != digestA {
			t.Errorf("%s: %q, %v", ref, got, err)
		}
	}
	for _, r := range *requests {
		if strings.HasPrefix(r, "GET /v2/") {
			t.Errorf("%s counts as a pull", r)
		}
	}
}

func TestEveryDoubtIsAnError(t *testing.T) {
	for ref, want := range map[string]string{
		"pub/app:gone":       "no longer exists",
		"priv/app:1":         "needs a login",
		"pub/app:limited":    "429",
		"pub/app:odd":        "did not confirm",
		"pub/app@" + digestB: "did not confirm",
	} {
		c, host, _ := fakeRegistry(t)
		if got, err := c.Digest(context.Background(), host+"/"+ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q, %v, want an error with %q", ref, got, err, want)
		}
	}
}

func TestUnreachableRegistryIsAskedOnce(t *testing.T) {
	calls := 0
	c := &Client{CheckHost: func(context.Context, string) error { calls++; return errors.New("offline") }}
	for range 3 {
		if _, err := c.Digest(context.Background(), "reg.example/app:1"); err == nil || !strings.Contains(err.Error(), "offline") {
			t.Fatalf("err = %v", err)
		}
	}
	if calls != 1 {
		t.Errorf("%d attempts", calls)
	}
}

func TestRegistryOfThisHostDoesNotCount(t *testing.T) {
	for _, host := range []string{"localhost:5000", "127.0.0.1", "10.1.2.3:5000", "192.168.1.5", "100.100.1.1", "[::1]:5000", "169.254.1.1"} {
		if err := publicHost(context.Background(), host); err == nil {
			t.Errorf("%s was accepted", host)
		}
	}
	if err := publicHost(context.Background(), "9.9.9.9"); err != nil {
		t.Errorf("public address: %v", err)
	}
}
