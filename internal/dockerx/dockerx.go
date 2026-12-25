// Package dockerx talks to the Docker CLI (docker inspect, docker exec). No Docker SDK.
package dockerx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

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

func (d *Docker) ids(ctx context.Context, args ...string) ([]string, error) {
	b, err := d.out(ctx, args...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(b)), nil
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

// Containers returns all containers (running and stopped) with full inspect data.
func (d *Docker) Containers(ctx context.Context, withDiff bool) ([]Container, error) {
	ids, err := d.ids(ctx, "ps", "-aq", "--no-trunc")
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	b, err := d.out(ctx, append([]string{"inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	return ParseContainers(ctx, b, func(id string) int {
		if !withDiff {
			return -1
		}
		return d.diffCount(ctx, id)
	})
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

// Volumes lists all volumes with inspect data.
func (d *Docker) Volumes(ctx context.Context) ([]Volume, error) {
	names, err := d.ids(ctx, "volume", "ls", "-q")
	if err != nil || len(names) == 0 {
		return nil, err
	}
	b, err := d.out(ctx, append([]string{"volume", "inspect"}, names...)...)
	if err != nil {
		return nil, err
	}
	return ParseVolumes(b)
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

func (d *Docker) Networks(ctx context.Context) ([]Network, error) {
	ids, err := d.ids(ctx, "network", "ls", "-q", "--no-trunc")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	b, err := d.out(ctx, append([]string{"network", "inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, err
	}
	var res []Network
	for _, rr := range raws {
		var n struct{ Name, Driver string }
		if err := json.Unmarshal(rr, &n); err != nil {
			return nil, err
		}
		res = append(res, Network{Name: n.Name, Driver: n.Driver, Raw: rr})
	}
	return res, nil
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
		}
		if err := json.Unmarshal(rr, &i); err != nil {
			return nil, err
		}
		res = append(res, ImageInfo{ID: i.ID, Tags: i.RepoTags, RepoDigests: i.RepoDigests, Raw: rr})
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
