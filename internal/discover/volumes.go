package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

// bindDevice returns the host directory behind a "local" volume with the options type=none,
// o=bind, or "". Docker mounts it over the mountpoint only while a container uses the volume, and a
// rootless daemon does so in a mount namespace of its own. The mountpoint is therefore no place to
// look for the data. A restore writes to the same directory.
func bindDevice(options map[string]string) string {
	for _, o := range strings.Split(options["o"], ",") {
		if (o == "bind" || o == "rbind") && filepath.IsAbs(options["device"]) {
			return filepath.Clean(options["device"])
		}
	}
	return ""
}

// volumeFiles returns the directory with the files of a volume. When it cannot be archived, state
// and reason say why. inUse tells whether a container has the volume: then missing files are a gap
// that the operator has to look at, not a leftover.
func volumeFiles(v dockerx.Volume, inUse bool) (dir, state, reason string) {
	unreadable := model.StateUnsupported
	switch t := v.Options["type"]; {
	case v.Driver != "local" || (t != "" && t != "none"):
		return v.Mountpoint, unreadable, fmt.Sprintf("remote/custom volume driver (%s %s) is not host-accessible", v.Driver, t)
	case bindDevice(v.Options) == "" && v.Options["device"] != "":
		return v.Mountpoint, unreadable, fmt.Sprintf("volume device %s is not a bind mount with an absolute path", v.Options["device"])
	case bindDevice(v.Options) == "":
		if !dirExists(v.Mountpoint) {
			return v.Mountpoint, unreadable, "volume mountpoint not accessible on host"
		}
		return v.Mountpoint, "", ""
	}
	device := bindDevice(v.Options)
	dir = canon(device)
	if dir == "/" || pseudoMount(dir) {
		return dir, unreadable, "volume is a bind mount of " + device + ", which is not archived as a volume"
	}
	if !dirExists(dir) {
		if inUse {
			unreadable = model.StateRequiresConfig
		}
		return dir, unreadable, fmt.Sprintf("BIND_VOLUME_MISSING: the directory %s behind the volume does not exist; mount or create it, or add the volume to volumes.exclude", device)
	}
	return dir, "", ""
}

// hiddenFiles reports whether the mountpoint of a bind volume has files of its own, which a
// container never sees.
func hiddenFiles(mountpoint, dir string) bool {
	d1, i1, ok1 := devIno(mountpoint)
	d2, i2, ok2 := devIno(dir)
	if !ok1 || (ok2 && d1 == d2 && i1 == i2) { // mounted right now
		return false
	}
	ents, err := os.ReadDir(mountpoint)
	return err == nil && len(ents) > 0
}
