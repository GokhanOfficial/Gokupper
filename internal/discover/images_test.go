package discover

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// imageBuilder runs discovery on a host with one container per image.
func imageBuilder(t *testing.T, containers, images string) *Builder {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"containers": containers, "images": images,
		"docker": `#!/bin/sh
case "$1" in
version) echo 29.0 ;;
ps) echo c1 ;;
inspect) cat '` + dir + `/containers' ;;
image) cat '` + dir + `/images' ;;
esac
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.HostDirs, cfg.SystemPaths, cfg.Discovery.SQLite = nil, nil, false
	return &Builder{Cfg: cfg, D: &dockerx.Docker{Bin: filepath.Join(dir, "docker")}}
}

func imageSource(t *testing.T, b *Builder) (*model.Source, *Inventory) {
	t.Helper()
	inv, err := b.Build(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range inv.Sources {
		if s.Kind == model.KindImage {
			return s, inv
		}
	}
	return nil, inv
}

// The outputs are those of Docker 29 with the containerd image store: every image has a
// repository digest there, and it equals the image ID.
func TestImagesThatCannotBePulledAreSaved(t *testing.T) {
	a, other := digest("a"), digest("b")
	pulled := `"Identity":{"Pull":[{"Repository":"docker.io/library/app"}]}`
	for _, tc := range []struct {
		name, ref, image string
		registry         map[string]string // what the registry offers without a login: name -> digest
		registryErr      error
		saved            bool
		reason           string
		asked            bool
	}{
		{name: "built, containerd store", ref: "app:1", saved: true, reason: "built or loaded",
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"],"Identity":{"Build":[{"Ref":"x"}]}}`},
		{name: "loaded, containerd store", ref: "app:1", saved: true, reason: "built or loaded",
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"]}`},
		{name: "built, classic store", ref: "app:1", saved: true, reason: "built or loaded",
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":[]}`},
		{name: "pulled", ref: "app:1", asked: true, registry: map[string]string{"docker.io/library/app:1": a, "docker.io/library/app@" + a: a},
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"],` + pulled + `}`},
		{name: "pulled, classic store", ref: "app:1", asked: true, registry: map[string]string{"docker.io/library/app:1": a, "docker.io/library/app@" + a: a},
			image: `{"Id":"` + other + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"]}`},
		{name: "private or unreachable registry", ref: "app:1", asked: true, saved: true, reason: "no route", registryErr: errors.New("no route"),
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"],` + pulled + `}`},
		{name: "tag deleted", ref: "app:1", asked: true, saved: true, reason: "app:1", registry: map[string]string{"docker.io/library/app@" + a: a},
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"],` + pulled + `}`},
		{name: "digest deleted", ref: "app:1", asked: true, saved: true, reason: a, registry: map[string]string{"docker.io/library/app:1": other},
			image: `{"Id":"` + a + `","RepoTags":["app:1"],"RepoDigests":["app@` + a + `"],` + pulled + `}`},
		{name: "container uses a local alias", ref: "mine:1", saved: true, reason: "mine:1", registry: map[string]string{"docker.io/library/app@" + a: a},
			image: `{"Id":"` + a + `","RepoTags":["app:1","mine:1"],"RepoDigests":["app@` + a + `","mine@` + a + `"],` + pulled + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := imageBuilder(t, `[{"Id":"c1","Name":"/web","Image":"`+tc.image[7:7+71]+`","Config":{"Image":"`+tc.ref+`"}}]`, "["+tc.image+"]")
			asked := false
			b.ImageDigest = func(_ context.Context, name string) (string, error) {
				asked = true
				if strings.Contains(name, "mine") {
					t.Errorf("the registry was asked for the local name %s", name)
				}
				if tc.registryErr != nil {
					return "", tc.registryErr
				}
				if d := tc.registry[name]; d != "" {
					return d, nil
				}
				return "", errors.New(name + " not found")
			}
			s, _ := imageSource(t, b)
			if (s != nil) != tc.saved || asked != tc.asked {
				t.Fatalf("source = %+v, registry asked = %v, want saved %v, asked %v", s, asked, tc.saved, tc.asked)
			}
			if s != nil && (s.State != model.StateDetected || !strings.Contains(strings.Join(s.Notes, "\n"), tc.reason)) {
				t.Errorf("state %s, notes %q, want a note with %q", s.State, s.Notes, tc.reason)
			}
		})
	}
}

func TestMovedTagIsNoted(t *testing.T) {
	a, newer := digest("a"), digest("b")
	b := imageBuilder(t, `[{"Id":"c1","Name":"/web","Image":"`+a+`","Config":{"Image":"app:1"}}]`,
		`[{"Id":"`+a+`","RepoTags":["app:1"],"RepoDigests":["app@`+a+`"],"Identity":{"Pull":[{"Repository":"docker.io/library/app"}]}}]`)
	b.ImageDigest = func(_ context.Context, name string) (string, error) {
		if strings.Contains(name, "@") {
			return a, nil
		}
		return newer, nil
	}
	s, inv := imageSource(t, b)
	if s != nil || !strings.Contains(strings.Join(inv.Notes, "\n"), "IMAGE_TAG_MOVED: app:1") || !strings.Contains(strings.Join(inv.Notes, "\n"), a) {
		t.Fatalf("source %+v, notes %q", s, inv.Notes)
	}
}

func TestDisabledImageSavingAsksNoRegistry(t *testing.T) {
	a := digest("a")
	b := imageBuilder(t, `[{"Id":"c1","Name":"/web","Image":"`+a+`","Config":{"Image":"app:1"}}]`,
		`[{"Id":"`+a+`","RepoTags":["app:1"],"RepoDigests":["app@`+a+`"],"Identity":{"Build":[{"Ref":"x"}]}}]`)
	b.Cfg.Discovery.SaveCustomImages = false
	b.ImageDigest = func(context.Context, string) (string, error) { t.Error("registry asked"); return "", nil }
	if s, _ := imageSource(t, b); s == nil || s.State != model.StateExcluded {
		t.Fatalf("source = %+v, want excluded", s)
	}
}
