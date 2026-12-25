package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/status"
	"gokupper/internal/sysutil"
)

func newTestRunner(t *testing.T, dockerScript string) *Runner {
	t.Helper()
	home := t.TempDir()
	cfg := config.Default()
	cfg.HostDirs = nil
	cfg.SystemPaths = nil
	cfg.Discovery.SQLite = false
	cfg.MinFreeDiskMB = 0
	cfg.Timeouts.Retries = 0
	bin := filepath.Join(home, "docker-fixture")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+dockerScript), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp, err := sysutil.NewTmp(filepath.Join(home, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	rc := rclone.New(":local:", filepath.Join(t.TempDir(), "gokupper"), "", nil)
	rc.Retries = 0
	cfg.Rclone.AllowUnencrypted = true
	return &Runner{
		ImageDigest: func(_ context.Context, name string) (string, error) { // every image can be pulled
			_, digest, _ := strings.Cut(name, "@")
			return digest, nil
		},
		Cfg: cfg, Home: home, Version: "test", RC: rc, Repo: &repo.Repo{RC: rc},
		D: &dockerx.Docker{Bin: bin}, Log: sysutil.NewLogger(filepath.Join(home, "logs"), 0, io.Discard),
		Tmp: tmp, Status: status.Load(filepath.Join(home, "status.json"), "test", cfg.StatusHistory),
	}
}

func setupLocalBackup(t *testing.T, r *Runner) {
	t.Helper()
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone missing")
	}
	// Preflight uses the CLI on PATH, while discovery uses the injected client.
	t.Setenv("PATH", filepath.Dir(r.D.Bin)+":"+os.Getenv("PATH"))
	if err := os.Link(r.D.Bin, filepath.Join(filepath.Dir(r.D.Bin), "docker")); err != nil {
		t.Fatal(err)
	}
}

func TestDockerDiscoveryFailureDoesNotPromoteBackup(t *testing.T) {
	r := newTestRunner(t, `if [ "$1" = "$TEST_GOKUPPER_FAIL_DOCKER_COMMAND" ]; then
    echo "fixture Docker $1 failure" >&2
    exit 1
fi
case "$1" in
version) echo 28 ;;
ps) echo 'container-id' ;;
inspect) echo '[{"Id":"container-id","Name":"/app","Image":"image-id"}]' ;;
image) echo '[{"Id":"image-id"}]' ;;
diff|network|volume) ;;
*) exit 1 ;;
esac`)
	setupLocalBackup(t, r)
	r.Cfg.Discovery.Docker = false
	first, err := r.Run(context.Background(), Options{})
	if err != nil || !first.Complete {
		t.Fatalf("explicit host-only backup failed: %v", err)
	}
	latestPath := filepath.Join(r.RC.Base, repo.LatestName)
	before, err := os.ReadFile(latestPath)
	if err != nil {
		t.Fatal(err)
	}
	r.Cfg.Discovery.Docker = true
	for _, command := range []string{"version", "network", "image"} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("TEST_GOKUPPER_FAIL_DOCKER_COMMAND", command)
			if _, err := r.Run(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "fixture Docker "+command+" failure") {
				t.Fatalf("expected Docker discovery failure, got %v", err)
			}
			after, err := os.ReadFile(latestPath)
			if err != nil || string(after) != string(before) {
				t.Fatalf("bad backup changed latest: %s, %v", after, err)
			}
			sets, err := r.Repo.ListSets(context.Background())
			if err != nil || len(sets) != 1 || sets[0].ID != first.SetID || !sets[0].Complete {
				t.Fatalf("unexpected sets after unsuccessful backup: %+v, %v", sets, err)
			}
		})
	}
}

func TestUnverifiedCommitIsNotReportedAsSuccess(t *testing.T) {
	r := newTestRunner(t, "exit 1\n")
	setupLocalBackup(t, r)
	r.Cfg.Discovery.Docker = false
	first, err := r.Run(context.Background(), Options{})
	if err != nil || !first.Complete {
		t.Fatalf("initial backup failed: %v", err)
	}
	lastSuccess := r.Status.S.General.LastSuccessAt
	if lastSuccess == nil {
		t.Fatal("initial backup success time is missing")
	}
	actualRclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_GOKUPPER_REAL_RCLONE", actualRclone)
	stub := filepath.Join(r.Home, "rclone-fixture")
	script := `#!/bin/sh
if [ "$1" = rcat ]; then
    case "$2" in
        */complete.json)
            printf '%s\n' '{"set_id":"corrupt"}' | "$TEST_GOKUPPER_REAL_RCLONE" "$@"
            exit "$?"
            ;;
    esac
fi
exec "$TEST_GOKUPPER_REAL_RCLONE" "$@"
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r.RC.Bin = stub
	res, err := r.Run(context.Background(), Options{})
	if err == nil || !strings.Contains(err.Error(), "invalid complete marker") || res.Complete {
		t.Fatalf("expected an unverified commit failure, got %+v, %v", res, err)
	}
	latest, _, _, err := r.Repo.ResolveLatest(context.Background())
	if err != nil || latest.SetID != first.SetID {
		t.Fatalf("failed commit changed latest: %+v, %v", latest, err)
	}
	updated := status.Load(r.Status.Path, r.Version, r.Cfg.StatusHistory).S.General
	if updated.LastSuccessAt == nil || !updated.LastSuccessAt.Equal(*lastSuccess) ||
		updated.LastResult == nil || *updated.LastResult != "incomplete" ||
		updated.ErrorCodes[status.ErrVerificationFailed] != 1 {
		t.Fatalf("failed commit was not reported correctly: %+v", updated)
	}
}

func TestFailedContainerRestartLeavesBackupIncomplete(t *testing.T) {
	r := newTestRunner(t, `case "$1" in
version) echo 28 ;;
ps) echo 'container-id' ;;
inspect)
    if [ "$2" = --format ]; then
        echo 'container-id true'
    else
        echo '[{"Id":"container-id","Name":"/app","State":{"Running":true},"Mounts":[{"Type":"volume","Name":"fixture","Destination":"/data","RW":true}]}]'
    fi
    ;;
network|diff|stop) ;;
volume)
    case "$2" in
        ls) echo fixture ;;
        inspect) cat "$TEST_GOKUPPER_VOLUME_JSON" ;;
        *) exit 1 ;;
    esac
    ;;
start) echo 'fixture restart failure' >&2; exit 1 ;;
*) exit 1 ;;
esac`)
	setupLocalBackup(t, r)
	volume := t.TempDir()
	if err := os.WriteFile(filepath.Join(volume, "data"), []byte("volume fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	volumeJSON := filepath.Join(r.Home, "volume-info.json")
	if err := os.WriteFile(volumeJSON, fmt.Appendf(nil, `[{"Name":"fixture","Driver":"local","Mountpoint":%q}]`, volume), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_GOKUPPER_VOLUME_JSON", volumeJSON)
	r.Cfg.Strategies = []config.Strategy{{Container: "app", Action: "stop", AllowStop: true}}
	res, err := r.Run(context.Background(), Options{})
	if err != nil || res.Complete {
		t.Fatalf("expected an incomplete backup, got %+v, %v", res, err)
	}
	var failedVolume bool
	for _, source := range res.Manifest.Results {
		if source.Source.Kind == model.KindVolume && source.Source.State == model.StateFailed &&
			strings.Contains(source.Error, "fixture restart failure") {
			failedVolume = true
		}
	}
	if !failedVolume {
		t.Fatal("manifest does not show the failed volume restart")
	}
	for _, path := range []string{
		filepath.Join(r.RC.Base, repo.LatestName),
		filepath.Join(r.RC.Base, repo.SetPath(res.SetID), repo.CompleteName),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("incomplete set published %s: %v", path, err)
		}
	}
	b, err := os.ReadFile(r.statePath())
	if err != nil || !strings.Contains(string(b), "\"container-id\"") {
		t.Fatalf("pending restart not saved: %s, %v", b, err)
	}
}

func TestFailedStopPreventsArchiveAndRestartsContainer(t *testing.T) {
	r := newTestRunner(t, `case "$1" in
inspect) echo 'container-id true' ;;
stop)
    if ! grep -q '"container-id"' "$TEST_GOKUPPER_JOURNAL"; then
        echo 'stop issued before journaling' > "$TEST_GOKUPPER_ACTIONS"
        exit 1
    fi
    echo "stop $2" > "$TEST_GOKUPPER_ACTIONS"
    echo 'fixture stop failure' >&2
    exit 1
    ;;
start) echo "start $2" >> "$TEST_GOKUPPER_ACTIONS" ;;
*) exit 1 ;;
esac`)
	actions := filepath.Join(r.Home, "actions")
	t.Setenv("TEST_GOKUPPER_ACTIONS", actions)
	t.Setenv("TEST_GOKUPPER_JOURNAL", r.statePath())
	if err := r.saveState(runState{}); err != nil {
		t.Fatal(err)
	}
	source := &model.Source{ID: "vol-fixture", Kind: model.KindVolume, Meta: map[string]string{"stop": "app"}}
	result, _ := r.backupSource(context.Background(), source, "sets/fixture", false)
	if result.Archive != nil || !strings.Contains(result.Error, "fixture stop failure") {
		t.Fatalf("expected source to fail at quiescence, got %+v", result)
	}
	if got, err := os.ReadFile(actions); err != nil || string(got) != "stop container-id\nstart container-id\n" {
		t.Fatalf("unexpected actions: %q, %v", got, err)
	}
	if len(r.journal.Stopped) != 0 {
		t.Fatalf("successful compensating start left an entry: %+v", r.journal)
	}
}

func TestJournalFailureDoesNotStopContainer(t *testing.T) {
	r := newTestRunner(t, `case "$1" in
inspect) echo 'container-id true' ;;
*) echo "$1" >> "$TEST_GOKUPPER_ACTIONS" ;;
esac`)
	actions := filepath.Join(r.Home, "actions")
	t.Setenv("TEST_GOKUPPER_ACTIONS", actions)
	if err := os.MkdirAll(r.statePath(), 0o700); err != nil {
		t.Fatal(err)
	}
	err := r.stopContainers(context.Background(), []string{"app"})
	if err == nil || !strings.Contains(err.Error(), "write backup journal") {
		t.Fatalf("expected a journal write failure, got %v", err)
	}
	if _, err := os.Stat(actions); !os.IsNotExist(err) {
		t.Fatalf("container was modified after journal write failed: %v", err)
	}
}

func TestFailedRecoveryKeepsPendingContainersForRetry(t *testing.T) {
	r := newTestRunner(t, `if [ "$1" != start ]; then exit 1; fi
echo "$2" >> "$TEST_GOKUPPER_ACTIONS"
if [ "$2" = pending ] && [ ! -e "$TEST_GOKUPPER_CAN_RESTART" ]; then
    echo 'fixture restart failure' >&2
    exit 1
fi`)
	actions := filepath.Join(r.Home, "actions")
	canRestart := filepath.Join(r.Home, "can-restart")
	t.Setenv("TEST_GOKUPPER_ACTIONS", actions)
	t.Setenv("TEST_GOKUPPER_CAN_RESTART", canRestart)
	if err := r.saveState(runState{Stopped: []string{"restored", "pending"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "fixture restart failure") {
		t.Fatalf("expected failed recovery to block the backup, got %v", err)
	}
	var persisted runState
	b, err := os.ReadFile(r.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &persisted); err != nil || !slices.Equal(persisted.Stopped, []string{"pending"}) {
		t.Fatalf("expected only the pending restart in the journal: %+v, %v", persisted, err)
	}
	if err := os.WriteFile(canRestart, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.RecoverInterrupted(context.Background()); err != nil {
		t.Fatalf("retry did not recover the journal: %v", err)
	}
	if got, err := os.ReadFile(actions); err != nil || string(got) != "restored\npending\npending\n" {
		t.Fatalf("unexpected restart actions: %q, %v", got, err)
	}
	if _, err := os.Stat(r.statePath()); !os.IsNotExist(err) {
		t.Fatalf("successfully recovered journal was not removed: %v", err)
	}
}
