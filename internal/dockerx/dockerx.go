// Package dockerx talks to the Docker CLI (docker inspect, docker exec). No Docker SDK.
package dockerx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gokupper/internal/sysutil"
)

type Mount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	Driver      string `json:"Driver"`
	RW          bool   `json:"RW"`
}

type Container struct {
	ID             string
	Name           string
	Image          string // as configured (tag)
	ImageID        string
	Running        bool
	Status         string
	Health         string // "", starting, healthy, unhealthy
	Env            map[string]string
	Labels         map[string]string
	Cmd            []string
	Entrypoint     []string
	Mounts         []Mount
	Networks       []string
	Ports          []string
	Restart        string
	ComposeProject string
	ComposeDir     string
	ComposeFiles   []string
	ComposeService string
	DependsOn      []string // compose service names
	Links          []string
	ExposedPorts   []string
	DiffCount      int             // writable-layer changes, -1 unknown
	Raw            json.RawMessage `json:"-"`
}

type Volume struct {
	Name       string
	Driver     string
	Mountpoint string
	Labels     map[string]string
	Options    map[string]string
	Anonymous  bool
	Raw        json.RawMessage `json:"-"`
}

type Network struct {
	Name   string
	Driver string
	Raw    json.RawMessage `json:"-"`
}

type ImageInfo struct {
	ID          string
	Tags        []string
	RepoDigests []string
	PulledFrom  []string // repositories Docker remembers pulling it from (Docker 29 and later)
	Size        int64
	Raw         json.RawMessage `json:"-"`
}

// Docker is the CLI client.
type Docker struct {
	Bin string
}

func New() *Docker { return &Docker{Bin: "docker"} }

func (d *Docker) out(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	var o bytes.Buffer
	eb := sysutil.NewLimitedBuffer(2048)
	cmd.Stdout = &o
	cmd.Stderr = eb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(eb.String()))
	}
	return o.Bytes(), nil
}

// Run executes an arbitrary docker command and returns stdout.
func (d *Docker) Run(ctx context.Context, args ...string) ([]byte, error) { return d.out(ctx, args...) }

func (d *Docker) Available(ctx context.Context) (string, error) {
	b, err := d.out(ctx, "version", "--format", "{{.Server.Version}}")
	return strings.TrimSpace(string(b)), err
}

// Vanished is an object that was removed while it was being looked at.
type Vanished struct{ ID, Name string }

// inspectAll inspects everything that a listing returns, as "ID=name" or only as names. On a busy
// host objects come and go between the two commands, and one unknown ID fails `docker inspect` for
// all of them. The proof is a second listing, not the error text: when it no longer has an ID, the
// inspection is repeated with the new listing, which also contains whatever replaced the removed
// object. When everything is still there after a second attempt, the error stands.
func (d *Docker) inspectAll(ctx context.Context, list, inspect []string) (out []byte, vanished []Vanished, err error) {
	const attempts = 10
	names := func() (ids []string, byID map[string]string, err error) {
		b, err := d.out(ctx, list...)
		byID = map[string]string{}
		for _, f := range strings.Fields(string(b)) {
			id, name, ok := strings.Cut(f, "=")
			if !ok {
				name = id
			}
			ids = append(ids, id)
			byID[id] = name
		}
		return ids, byID, err
	}
	seen := map[string]string{}
	unexplained := false // an inspection failed although everything was still listed
	ids, byID, err := names()
	if err != nil {
		return nil, nil, err
	}
	for attempt := 1; len(ids) > 0; attempt++ {
		maps.Copy(seen, byID)
		if out, err = d.out(ctx, append(slices.Clone(inspect), ids...)...); err == nil {
			break
		}
		before := byID
		var lerr error
		if ids, byID, lerr = names(); lerr != nil {
			return nil, nil, lerr
		}
		gone := false
		for id := range before {
			_, still := byID[id]
			gone = gone || !still
		}
		if attempt == attempts || (!gone && unexplained) {
			return nil, nil, err
		}
		if !gone { // an object that is just being removed can still be listed
			unexplained = true
			if serr := sysutil.Sleep(ctx, 500*time.Millisecond); serr != nil {
				return nil, nil, err
			}
		}
		out = nil
	}
	present := map[string]bool{}
	for _, name := range byID {
		present[name] = true
	}
	for _, id := range slices.Sorted(maps.Keys(seen)) {
		if _, still := byID[id]; !still && !present[seen[id]] { // same name: it was only recreated
			vanished = append(vanished, Vanished{ID: id, Name: seen[id]})
		}
	}
	return out, vanished, nil
}

type rawInspect struct {
	ID      string `json:"Id"`
	Name    string
	Image   string
	Created string
	State   struct {
		Running bool
		Status  string
		Health  *struct{ Status string }
	}
	Config struct {
		Image        string
		Env          []string
		Cmd          []string
		Entrypoint   []string
		Labels       map[string]string
		ExposedPorts map[string]struct{}
	}
	HostConfig struct {
		RestartPolicy struct{ Name string }
		Links         []string
		PortBindings  map[string][]struct{ HostIP, HostPort string }
	}
	Mounts          []Mount
	NetworkSettings struct {
		Networks map[string]json.RawMessage
	}
}

// Containers returns all containers (running and stopped) with full inspect data, and those that
// were removed meanwhile.
func (d *Docker) Containers(ctx context.Context, withDiff bool) ([]Container, []Vanished, error) {
	b, vanished, err := d.inspectAll(ctx, []string{"ps", "-a", "--no-trunc", "--format", "{{.ID}}={{.Names}}"}, []string{"inspect"})
	if err != nil || len(b) == 0 {
		return nil, vanished, err
	}
	cs, err := ParseContainers(ctx, b, func(id string) int {
		if !withDiff {
			return -1
		}
		return d.diffCount(ctx, id)
	})
	return cs, vanished, err
}

func (d *Docker) diffCount(ctx context.Context, id string) int {
	b, err := d.out(ctx, "diff", id)
	if err != nil {
		return -1
	}
	return bytes.Count(b, []byte("\n"))
}

// ParseContainers parses `docker inspect` output for containers (exported for tests).
func ParseContainers(ctx context.Context, b []byte, diff func(string) int) ([]Container, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, err
	}
	var res []Container
	for _, rr := range raws {
		var r rawInspect
		if err := json.Unmarshal(rr, &r); err != nil {
			return nil, err
		}
		c := Container{
			ID: r.ID, Name: strings.TrimPrefix(r.Name, "/"), Image: r.Config.Image, ImageID: r.Image,
			Running: r.State.Running, Status: r.State.Status, Env: map[string]string{}, Labels: r.Config.Labels,
			Cmd: r.Config.Cmd, Entrypoint: r.Config.Entrypoint, Mounts: r.Mounts, Restart: r.HostConfig.RestartPolicy.Name,
			Links: r.HostConfig.Links, DiffCount: -1, Raw: rr,
		}
		if r.State.Health != nil {
			c.Health = r.State.Health.Status
		}
		for _, e := range r.Config.Env {
			k, v, _ := strings.Cut(e, "=")
			c.Env[k] = v
		}
		for n := range r.NetworkSettings.Networks {
			c.Networks = append(c.Networks, n)
		}
		sort.Strings(c.Networks)
		for p := range r.Config.ExposedPorts {
			c.ExposedPorts = append(c.ExposedPorts, p)
		}
		sort.Strings(c.ExposedPorts)
		for cp, binds := range r.HostConfig.PortBindings {
			for _, b := range binds {
				c.Ports = append(c.Ports, fmt.Sprintf("%s:%s->%s", b.HostIP, b.HostPort, cp))
			}
		}
		sort.Strings(c.Ports)
		l := c.Labels
		c.ComposeProject = l["com.docker.compose.project"]
		c.ComposeDir = l["com.docker.compose.project.working_dir"]
		c.ComposeService = l["com.docker.compose.service"]
		if cf := l["com.docker.compose.project.config_files"]; cf != "" {
			for _, f := range strings.Split(cf, ",") {
				f = strings.TrimSpace(f)
				if f != "" && !filepath.IsAbs(f) && c.ComposeDir != "" {
					f = filepath.Join(c.ComposeDir, f)
				}
				if f != "" {
					c.ComposeFiles = append(c.ComposeFiles, f)
				}
			}
		}
		if dep := l["com.docker.compose.depends_on"]; dep != "" {
			for _, p := range strings.Split(dep, ",") {
				if svc, _, _ := strings.Cut(p, ":"); svc != "" {
					c.DependsOn = append(c.DependsOn, svc)
				}
			}
		}
		if diff != nil {
			c.DiffCount = diff(c.ID)
		}
		res = append(res, c)
	}
	return res, nil
}

// Volumes lists all volumes with inspect data, and those that were removed meanwhile.
func (d *Docker) Volumes(ctx context.Context) ([]Volume, []Vanished, error) {
	b, vanished, err := d.inspectAll(ctx, []string{"volume", "ls", "-q"}, []string{"volume", "inspect"})
	if err != nil || len(b) == 0 {
		return nil, vanished, err
	}
	vs, err := ParseVolumes(b)
	return vs, vanished, err
}

func ParseVolumes(b []byte) ([]Volume, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, err
	}
	var res []Volume
	for _, rr := range raws {
		var v struct {
			Name, Driver, Mountpoint string
			Labels, Options          map[string]string
		}
		if err := json.Unmarshal(rr, &v); err != nil {
			return nil, err
		}
		res = append(res, Volume{Name: v.Name, Driver: v.Driver, Mountpoint: v.Mountpoint, Labels: v.Labels, Options: v.Options,
			Anonymous: IsAnonymousName(v.Name), Raw: rr})
	}
	return res, nil
}

// IsAnonymousName reports whether Docker generated the name of a volume.
func IsAnonymousName(n string) bool {
	if len(n) != 64 {
		return false
	}
	for _, r := range n {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// Networks lists all networks with inspect data, and those that were removed meanwhile.
func (d *Docker) Networks(ctx context.Context) ([]Network, []Vanished, error) {
	b, vanished, err := d.inspectAll(ctx, []string{"network", "ls", "--no-trunc", "--format", "{{.ID}}={{.Name}}"}, []string{"network", "inspect"})
	if err != nil || len(b) == 0 {
		return nil, vanished, err
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, nil, err
	}
	var res []Network
	for _, rr := range raws {
		var n struct{ Name, Driver string }
		if err := json.Unmarshal(rr, &n); err != nil {
			return nil, nil, err
		}
		res = append(res, Network{Name: n.Name, Driver: n.Driver, Raw: rr})
	}
	return res, vanished, nil
}

// Images inspects the given image IDs. IDs the daemon reports as non-existent (e.g. the image of a
// container was removed with `docker rmi -f`) are returned in missing instead of failing the call.
func (d *Docker) Images(ctx context.Context, ids []string) (infos []ImageInfo, missing []string, err error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}
	infos, err = d.inspectImages(ctx, ids)
	if err == nil || !isNoSuchImage(err) {
		return infos, nil, err
	}
	// One unknown ID fails the whole batch; inspect one by one to tell missing images apart.
	infos = nil
	for _, id := range ids {
		one, err := d.inspectImages(ctx, []string{id})
		switch {
		case err == nil:
			infos = append(infos, one...)
		case isNoSuchImage(err):
			missing = append(missing, id)
		default:
			return nil, nil, err
		}
	}
	return infos, missing, nil
}

func isNoSuchImage(err error) bool { return strings.Contains(err.Error(), "No such image") }

func (d *Docker) inspectImages(ctx context.Context, ids []string) ([]ImageInfo, error) {
	b, err := d.out(ctx, append([]string{"image", "inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, err
	}
	var res []ImageInfo
	for _, rr := range raws {
		var i struct {
			ID          string `json:"Id"`
			RepoTags    []string
			RepoDigests []string
			Size        int64
			Identity    struct{ Pull []struct{ Repository string } }
		}
		if err := json.Unmarshal(rr, &i); err != nil {
			return nil, err
		}
		info := ImageInfo{ID: i.ID, Tags: i.RepoTags, RepoDigests: i.RepoDigests, Size: i.Size, Raw: rr}
		for _, p := range i.Identity.Pull {
			info.PulledFrom = append(info.PulledFrom, p.Repository)
		}
		res = append(res, info)
	}
	return res, nil
}

// ExecCmd builds `docker exec` WITHOUT a TTY. env values are handed over through the docker
// client's environment (`-e KEY` with no value), so secrets never appear in process arguments.
func (d *Docker) ExecCmd(ctx context.Context, container string, env map[string]string, stdin bool, argv ...string) *exec.Cmd {
	args := []string{"exec"}
	if stdin {
		args = append(args, "-i")
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", k)
	}
	args = append(args, container)
	args = append(args, argv...)
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	cmd.Env = os.Environ()
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	return cmd
}

// ExecError is a failed client tool that ran in a container.
type ExecError struct {
	Tool   string
	Err    error // what exec returned, including errors of the writer that consumed the output
	Stderr string
}

func (e *ExecError) Error() string { return fmt.Sprintf("%s: %v: %s", e.Tool, e.Err, e.Stderr) }
func (e *ExecError) Unwrap() error { return e.Err }

// ExecOut runs a command inside the container and returns stdout.
func (d *Docker) ExecOut(ctx context.Context, container string, env map[string]string, argv ...string) ([]byte, error) {
	cmd := d.ExecCmd(ctx, container, env, false, argv...)
	var o bytes.Buffer
	eb := sysutil.NewLimitedBuffer(2048)
	cmd.Stdout = &o
	cmd.Stderr = eb
	if err := cmd.Run(); err != nil {
		return o.Bytes(), &ExecError{Tool: "exec " + argv[0], Err: err, Stderr: strings.TrimSpace(sysutil.Redact(eb.String()))}
	}
	return o.Bytes(), nil
}

// ReadFile reads a file inside a container (used for *_FILE secrets).
func (d *Docker) ReadFile(ctx context.Context, container, path string) (string, error) {
	b, err := d.ExecOut(ctx, container, nil, "cat", path)
	return strings.TrimRight(string(b), "\r\n"), err
}

// HasExecutable checks `command -v` inside the container.
func (d *Docker) HasExecutable(ctx context.Context, container, name string) bool {
	_, err := d.ExecOut(ctx, container, nil, "sh", "-c", "command -v "+shellQuote(name))
	return err == nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
