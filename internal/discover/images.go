package discover

import (
	"context"
	"fmt"
	"strings"

	"gokupper/internal/dockerx"
	"gokupper/internal/registry"
)

// pulledRepos returns the digests under which Docker has pulled an image, by repository. A
// repository digest alone proves nothing: the containerd image store gives one to images that were
// built or loaded here too, and to every local tag. There it equals the image ID, and only the
// identity that newer versions of Docker record tells where the image came from. In the classic
// store the ID is a different hash, and an image only gets a digest from a registry.
func pulledRepos(im dockerx.ImageInfo) map[string]string {
	recorded := map[string]bool{}
	for _, repo := range im.PulledFrom {
		if ref, err := registry.Parse(repo); err == nil {
			recorded[ref.Repo] = true
		}
	}
	pulled := map[string]string{}
	for _, name := range im.RepoDigests {
		ref, err := registry.Parse(name)
		if err == nil && ref.Digest != "" && (recorded[ref.Repo] || (len(recorded) == 0 && ref.Digest != im.ID)) {
			pulled[ref.Repo] = ref.Digest
		}
	}
	return pulled
}

const builtHere = "built or loaded on this host, no record of a pull"

// mustSave decides whether an image has to be in the backup, and why. It is left out only when
// its registry confirms, without a login, that exactly this image can be pulled again under every
// name (refs) that containers use for it. A tag that now points to a newer image is reported in
// moved: the old image is still available by its digest.
func (b *Builder) mustSave(ctx context.Context, im dockerx.ImageInfo, refs []string) (reason string, moved []string) {
	pulled := pulledRepos(im)
	if len(pulled) == 0 {
		return builtHere, nil
	}
	if b.ImageDigest == nil {
		b.ImageDigest = (&registry.Client{}).Digest
	}
	for _, name := range refs {
		ref, err := registry.Parse(name)
		if err != nil || pulled[ref.Repo] == "" || (ref.Digest != "" && ref.Digest != pulled[ref.Repo]) {
			return fmt.Sprintf("containers use it as %s, which is not the name it was pulled by", name), nil
		}
		digest := pulled[ref.Repo]
		if _, err := b.ImageDigest(ctx, ref.Repo+"@"+digest); err != nil {
			return "cannot be pulled again: " + err.Error(), nil
		}
		if ref.Tag == "" || ref.Digest != "" {
			continue
		}
		now, err := b.ImageDigest(ctx, ref.Repo+":"+ref.Tag)
		if err != nil {
			return "cannot be pulled again: " + err.Error(), nil
		}
		if now != digest {
			moved = append(moved, fmt.Sprintf("IMAGE_TAG_MOVED: %s is a newer image in the registry than the one in use here. A restore gets the newer one; for the old one run `docker pull %s@%s` and tag it before", name, ref.Repo, digest))
		}
	}
	return "", moved
}

// imageNote explains in the inventory and the dry run why an image is part of the backup.
func imageNote(im dockerx.ImageInfo, reason string) string {
	size := ""
	if im.Size > 0 {
		size = fmt.Sprintf(" (%d MiB before compression)", im.Size>>20)
	}
	n := "image is saved" + size + ": " + reason
	if len(im.Tags) == 0 {
		n += "; it has no tag, so it must be tagged by hand after a restore"
	}
	return strings.TrimSpace(n)
}
