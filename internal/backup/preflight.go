package backup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gokupper/internal/config"
	"gokupper/internal/rclone"
	"gokupper/internal/sysutil"
)

// Check is one preflight / doctor result.
type Check struct {
	Name   string
	OK     bool
	Fatal  bool // a failed fatal check blocks backup
	Detail string
}

// Preflight verifies tools, remote and disk. Used by backup (fatal ones abort) and by `doctor`.
func Preflight(ctx context.Context, cfg *config.Config, rc *rclone.Client, home string) []Check {
	return preflight(ctx, cfg, rc, home, false)
}

// PreflightReadOnly is Preflight for read-only commands (`doctor`, restore discovery): it creates
// no directory and measures free space on the filesystem Gokupper would use.
func PreflightReadOnly(ctx context.Context, cfg *config.Config, rc *rclone.Client, home string) []Check {
	return preflight(ctx, cfg, rc, home, true)
}

func preflight(ctx context.Context, cfg *config.Config, rc *rclone.Client, home string, readOnly bool) []Check {
	var cs []Check
	add := func(name string, ok, fatal bool, detail string) { cs = append(cs, Check{name, ok, fatal, detail}) }

	if out, err := exec.CommandContext(ctx, "tar", "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		add("gnu-tar", false, true, "GNU tar is required")
	} else {
		add("gnu-tar", true, true, strings.SplitN(string(out), "\n", 2)[0])
		if err := exec.CommandContext(ctx, "tar", "--acls", "--xattrs", "-cf", "-", "-T", "/dev/null").Run(); err != nil {
			add("tar-acl-xattr", false, false, "tar lacks --acls/--xattrs support: ACLs/xattrs would not be preserved")
		} else {
			add("tar-acl-xattr", true, false, "ACL and xattr preservation available")
		}
	}
	if v, err := rc.Version(ctx); err != nil {
		add("rclone", false, true, "rclone not usable: "+err.Error())
	} else {
		add("rclone", true, true, v)
		if rc.Remote == "" {
			add("rclone-remote", false, true, "rclone.remote is not configured in config.json")
		} else if _, err := rc.List(ctx, "", false); err != nil && err != rclone.ErrNotFound {
			add("rclone-remote", false, true, "remote not reachable: "+sysutil.Redact(err.Error()))
		} else {
			add("rclone-remote", true, true, "remote reachable")
			t, terr := rc.RemoteType(ctx)
			switch {
			case terr != nil:
				add("remote-encryption", false, true, "cannot determine remote type: "+terr.Error())
			case t == "crypt":
				add("remote-encryption", true, true, "rclone crypt remote")
			case cfg.Rclone.AllowUnencrypted:
				add("remote-encryption", true, false, "remote is NOT encrypted (type "+t+"); allowed by rclone.allow_unencrypted_remote")
			default:
				add("remote-encryption", false, true, "remote type "+t+" is not crypt: backups contain secrets (.env, keys). Use a crypt remote or set rclone.allow_unencrypted_remote=true")
			}
			if ab, err := rc.About(ctx); err == nil && ab != nil && ab.Free != nil {
				// rclone.About keeps a negative free only when the backend really reports a total,
				// so this is a genuine quota exhaustion, not an unknown (-1) sentinel.
				switch {
				case *ab.Free <= 0:
					add("remote-capacity", false, true, fmt.Sprintf("remote storage full / quota exceeded (free: %d MiB)", *ab.Free>>20))
				case *ab.Free <= 1<<30:
					add("remote-capacity", false, false, fmt.Sprintf("remote free: %d MiB", *ab.Free>>20))
				default:
					add("remote-capacity", true, false, fmt.Sprintf("remote free: %d MiB", *ab.Free>>20))
				}
			} else {
				add("remote-capacity", true, false, "backend does not report capacity (values recorded as null)")
			}
		}
	}
	if cfg.Discovery.Docker {
		if out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Output(); err != nil {
			add("docker", false, false, "Docker server could not be reached")
		} else {
			add("docker", true, false, "server "+strings.TrimSpace(string(out)))
		}
	}
	if cfg.Discovery.SQLite {
		if _, err := exec.LookPath("sqlite3"); err != nil {
			add("sqlite3", false, false, "sqlite3 CLI missing: SQLite sources cannot be backed up consistently")
		} else {
			add("sqlite3", true, false, "sqlite3 available")
		}
	}
	tmpDir := filepath.Join(home, "tmp")
	if readOnly {
		// Never create anything: measure the filesystem Gokupper would actually use.
		tmpDir = sysutil.ResolveTmpDir(home)
	} else {
		_ = os.MkdirAll(tmpDir, 0o700)
	}
	if free, err := sysutil.FreeBytes(tmpDir); err != nil {
		add("local-disk", false, true, err.Error())
	} else {
		min := uint64(cfg.MinFreeDiskMB) << 20
		add("local-disk", free >= min, true, fmt.Sprintf("free %d MiB, required minimum %d MiB", free>>20, cfg.MinFreeDiskMB))
	}
	return cs
}
