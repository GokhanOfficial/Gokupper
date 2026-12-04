package backup

import (
	"context"
	"testing"

	"gokupper/internal/model"
)

// A container whose image was force-removed (`docker rmi -f`) must not abort the whole
// backup: the missing image is reported as an unsupported source and the set completes.
func TestMissingContainerImageDoesNotAbortBackup(t *testing.T) {
	r := newTestRunner(t, `case "$1" in
version) echo 29 ;;
ps) echo 'c1 c2' ;;
inspect) echo '[{"Id":"c1","Name":"/gone","Image":"sha256:missing","Config":{"Image":"old/app:1"}},{"Id":"c2","Name":"/ok","Image":"sha256:present","Config":{"Image":"nginx:1"}}]' ;;
image)
  for a in "$@"; do
    if [ "$a" = "sha256:missing" ]; then
      echo "Error response from daemon: No such image: sha256:missing" >&2
      exit 1
    fi
  done
  echo '[{"Id":"sha256:present","RepoTags":["nginx:1"],"RepoDigests":["nginx@sha256:abc"]}]' ;;
diff|network|volume) ;;
*) exit 1 ;;
esac`)
	setupLocalBackup(t, r)
	res, err := r.Run(context.Background(), Options{})
	if err != nil {
		t.Fatalf("backup aborted on a missing image: %v", err)
	}
	if !res.Complete {
		t.Fatalf("set should be complete")
	}
	var found bool
	for _, s := range r.Inv.Sources {
		if s.Kind == model.KindImage && s.Image == "sha256:missing" {
			found = true
			if s.State != model.StateUnsupported {
				t.Fatalf("missing image state = %q, want unsupported", s.State)
			}
		}
	}
	if !found {
		t.Fatalf("missing image was skipped silently: %+v", r.Inv.Sources)
	}
}
