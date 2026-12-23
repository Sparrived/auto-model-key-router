package composeupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type runner func(context.Context, string, ...string) ([]byte, error)
type host struct {
	policy
	config, state string
	run           runner
}

func execute(ctx context.Context, cmd string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, cmd, args...)
	c.Dir = configRoot
	c.Env = []string{"PATH=/usr/bin:/bin", "HOME=/var/empty", "DOCKER_HOST=unix:///run/docker.sock", "COMPOSE_DISABLE_ENV_FILE=1", "LANG=C"}
	c.WaitDelay = 2 * time.Second
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	var out bytes.Buffer
	c.Stdout = &out
	// Compose diagnostics can contain environment values. Never send them to
	// journals or clients, including on failure.
	if err := c.Run(); err != nil {
		return nil, ErrRejected
	}
	return out.Bytes(), nil
}

func (h *host) docker(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return h.run(ctx, "/usr/bin/docker", args...)
}
func (h *host) compose(ctx context.Context, args ...string) ([]byte, error) {
	prefix := []string{"compose", "--project-directory", h.config, "--project-name", h.Project, "--file", filepath.Join(h.config, "compose.yaml"), "--file", filepath.Join(h.config, "compose.override.yaml")}
	return h.docker(ctx, append(prefix, args...)...)
}

type container struct {
	ID, Image string
	State     struct {
		Pid     int
		Running bool
		Health  *struct{ Status string }
	}
	Config struct {
		Image, User string
		Labels      map[string]string
	}
	HostConfig struct {
		NetworkMode                string
		Privileged, ReadonlyRootfs bool
		PidMode                    string
		CapAdd                     []string
	}
	Mounts []struct {
		Type, Name, Source, Destination string
		RW                              bool
	}
	RestartCount int
}

func (h *host) inspect(ctx context.Context) (container, error) {
	var current container
	data, err := h.docker(ctx, "ps", "--no-trunc", "--filter", "label=com.docker.compose.project="+h.Project, "--filter", "label=com.docker.compose.service="+h.Service, "--format", "{{.ID}}")
	id := strings.TrimSpace(string(data))
	if err != nil || !hashRE.MatchString(id) {
		return current, reasonCode("not_single_service")
	}
	data, err = h.docker(ctx, "container", "inspect", "--format", "{{json .}}", id)
	if err != nil || json.Unmarshal(data, &current) != nil || current.ID != id || !current.State.Running || current.State.Pid <= 1 {
		return current, reasonCode("container_missing")
	}
	labels := current.Config.Labels
	opts := current.HostConfig
	if labels["com.docker.compose.project"] != h.Project || labels["com.docker.compose.service"] != h.Service || labels["com.docker.compose.project.working_dir"] != h.config || labels["com.docker.compose.project.config_files"] != h.config+"/compose.yaml,"+h.config+"/compose.override.yaml" || opts.Privileged || !opts.ReadonlyRootfs || len(opts.CapAdd) > 0 || opts.PidMode != "" || opts.NetworkMode != "host" || len(current.Mounts) != 2 {
		return current, reasonCode("unsupported_deployment")
	}
	volume, control := false, false
	for _, m := range current.Mounts {
		switch m.Destination {
		case "/data":
			volume = m.Type == "volume" && m.Name == h.Volume && m.Source == h.volumePath() && m.RW
		case "/run/amkr-update":
			control = m.Type == "bind" && m.Source == m.Destination && !m.RW
		}
	}
	if !volume || !control {
		return current, reasonCode("untrusted_mounts")
	}
	return current, nil
}

func (h *host) volumePath() string {
	return filepath.Join("/var/lib/docker/volumes", h.Volume, "_data")
}

func (h *host) isolatedVolume(ctx context.Context, owner string) error {
	raw, err := h.docker(ctx, "volume", "inspect", "--format", "{{json .}}", h.Volume)
	var vol struct {
		Driver, Mountpoint string
		Options            map[string]string
	}
	if err != nil || json.Unmarshal(raw, &vol) != nil || vol.Driver != "local" || len(vol.Options) != 0 || vol.Mountpoint != h.volumePath() {
		return reasonCode("unsupported_volume")
	}
	ids, err := h.docker(ctx, "ps", "--no-trunc", "--filter", "volume="+h.Volume, "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(string(ids)) != owner {
		return reasonCode("volume_busy")
	}
	return nil
}

func (h *host) image(ctx context.Context, digest, version string) (string, error) {
	if !digestRE.MatchString(digest) {
		return "", ErrRejected
	}
	ref := repository + "@" + digest
	data, err := h.docker(ctx, "image", "inspect", "--format", "{{json .}}", ref)
	var img struct {
		ID, OS, Architecture string
		RepoDigests          []string
		Config               struct {
			Labels map[string]string
			User   string
		}
	}
	if err != nil || json.Unmarshal(data, &img) != nil || !digestRE.MatchString(img.ID) || img.OS != "linux" || img.Architecture != runtime.GOARCH || !slices.Contains(img.RepoDigests, ref) || img.Config.Labels["org.opencontainers.image.source"] != "https://github.com/Sparrived/auto-model-key-router" || img.Config.Labels["org.opencontainers.image.version"] != version || (img.Config.User != "amkr" && img.Config.User != "10001") {
		return "", reasonCode("image_mismatch")
	}
	return img.ID, nil
}

type readiness struct {
	Version  string   `json:"version"`
	Ready    *bool    `json:"ready"`
	Draining *bool    `json:"draining"`
	Active   *int     `json:"active_requests"`
	Workers  []string `json:"workers"`
}

func (h *host) probe(ctx context.Context, drain bool) (readiness, error) {
	var status readiness
	r, err := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:"+strconv.Itoa(h.Port)+"/health/update-ready", nil)
	if err != nil {
		return status, err
	}
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 4096}, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(r)
	if err != nil {
		return status, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || resp.StatusCode != 200 || len(b) > 65536 || json.Unmarshal(b, &status) != nil || !versionRE.MatchString(status.Version) || status.Draining == nil || *status.Draining != drain || status.Active == nil || *status.Active < 0 || status.Ready == nil || (!drain && !*status.Ready) || (drain && *status.Active != 0) {
		return status, reasonCode("not_ready")
	}
	for _, id := range status.Workers {
		if !hashRE.MatchString(id) {
			return status, ErrRejected
		}
	}
	slices.Sort(status.Workers)
	return status, nil
}

func (h *host) baseline(ctx context.Context, drain bool) (container, readiness, string, error) {
	var zero readiness
	if err := h.validateConfig(); err != nil {
		return container{}, zero, "", err
	}
	c, err := h.inspect(ctx)
	if err != nil {
		return c, zero, "", err
	}
	// Do not overwrite a manually changed deployment, even if the old image and
	// mounts still agree. Compare Compose's resolved configuration fingerprint.
	resolved, err := h.compose(ctx, "config", "--hash", h.Service)
	fields := strings.Fields(string(resolved))
	if err != nil || len(fields) != 2 || fields[0] != h.Service || !hashRE.MatchString(fields[1]) || fields[1] != c.Config.Labels["com.docker.compose.config-hash"] {
		return c, zero, "", reasonCode("compose_drift")
	}
	if err = h.isolatedVolume(ctx, c.ID); err != nil {
		return c, zero, "", err
	}
	s, err := h.probe(ctx, drain)
	if err != nil {
		return c, s, "", err
	}
	digest := h.Releases[s.Version].Digest
	if !digestRE.MatchString(digest) || c.Config.Image != repository+"@"+digest {
		return c, s, "", reasonCode("unknown_or_derived")
	}
	if id, err := h.image(ctx, digest, s.Version); err != nil || id != c.Image {
		return c, s, "", reasonCode("unknown_or_derived")
	}
	raw, err := os.ReadFile(filepath.Join(h.config, "compose.override.yaml"))
	if err != nil || !bytes.Equal(raw, override(h.Service, digest)) {
		return c, s, "", reasonCode("pin_drift")
	}
	return c, s, digest, nil
}

func (h *host) prepare(ctx context.Context, j *journal, dry bool) error {
	c, s, old, err := h.baseline(ctx, false)
	if err != nil {
		return err
	}
	if !h.permits(s.Version, j.Version, old) {
		return reasonCode("not_approved")
	}
	j.Old = old
	j.PreviousVersion = s.Version
	j.OldID = c.Image
	j.ContainerID = c.ID
	j.ConfigHash = h.ConfigHash
	j.Workers = s.Workers
	j.Target = h.Releases[j.Version].Digest
	targetID, err := registryTarget(ctx, j.Version, j.Target, runtime.GOARCH, remote)
	if err != nil {
		return err
	}
	if err = h.reserve(ctx); err != nil {
		return err
	}
	if dry {
		return nil
	}
	if _, err = h.run(ctx, "/usr/bin/docker", "pull", "--platform", h.Platform, repository+"@"+j.Target); err != nil {
		return reasonCode("pull_failed")
	}
	if id, err := h.image(ctx, j.Target, j.Version); err != nil || id != targetID {
		return reasonCode("image_mismatch")
	}
	if err = h.reserve(ctx); err != nil {
		return err
	}
	plan := filepath.Join(h.state, j.ID)
	for _, name := range []string{"compose.yaml", "compose.override.yaml", "policy.json"} {
		raw, err := os.ReadFile(filepath.Join(h.config, name))
		if err != nil {
			return err
		}
		if err = atomicWrite(filepath.Join(plan, name), raw); err != nil {
			return err
		}
	}
	return nil
}

// Keep a margin for the journal, Compose and the rollback even on a shared
// filesystem. The archive is written with sparse-file support and no compression.
func (h *host) reserve(ctx context.Context) error {
	b, err := h.run(ctx, "/usr/bin/du", "-sx", "--block-size=1", h.volumePath())
	fields := strings.Fields(string(b))
	if err != nil || len(fields) != 2 {
		return reasonCode("volume_size_unknown")
	}
	used, err := strconv.ParseUint(fields[0], 10, 60)
	if err != nil {
		return reasonCode("volume_size_unknown")
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(h.state, &fs) != nil || fs.Bavail*uint64(fs.Bsize) < used+used/5+(256<<20) {
		return reasonCode("backup_space")
	}
	return nil
}

func (h *host) check(j *journal) error {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	c, s, old, err := h.baseline(ctx, true)
	if err != nil || j.ConfigHash != h.ConfigHash || c.ID != j.ContainerID || c.Image != j.OldID || old != j.Old || s.Version != j.PreviousVersion || !slices.Equal(s.Workers, j.Workers) || !h.permits(s.Version, j.Version, old) || h.Releases[j.Version].Digest != j.Target {
		return ErrRejected
	}
	_, err = h.image(ctx, j.Target, j.Version)
	return err
}

func (h *host) snapshot(j *journal) error {
	// The HTTP response must leave the Unix socket before stopping its client.
	time.Sleep(500 * time.Millisecond)
	if err := h.check(j); err != nil {
		return errAborted
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := h.docker(ctx, "stop", "--time", "35", j.ContainerID); err != nil {
		return err
	}
	if err := h.isolatedVolume(ctx, ""); err != nil {
		return err
	}
	state, err := h.docker(ctx, "inspect", "--format", "{{.State.ExitCode}}", j.ContainerID)
	if code := strings.TrimSpace(string(state)); err != nil || (code != "0" && code != "130") {
		return reasonCode("unclean_stop")
	}
	// Archive the whole quiescent volume including WAL and auth; no symlink
	// dereferencing, no script execution, no automatic restore of rotating data.
	archive := filepath.Join(h.state, j.ID, "data.tar")
	if _, err := h.run(ctx, "/usr/bin/tar", "--create", "--one-file-system", "--numeric-owner", "--sparse", "--file", archive, "--directory", h.volumePath(), "."); err != nil {
		_ = os.Remove(archive)
		return err
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = f.Sync(); err != nil {
		return err
	}
	checksum := sha256.New()
	if n, err := io.Copy(checksum, f); err != nil || n == 0 {
		return reasonCode("backup_failed")
	}
	if err = atomicWrite(archive+".sha256", []byte(hex.EncodeToString(checksum.Sum(nil))+"  data.tar\n")); err != nil {
		return err
	}
	return h.isolatedVolume(ctx, "")
}

func (h *host) replace(j *journal, rollback bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	raw, err := os.ReadFile(filepath.Join(h.config, "compose.yaml"))
	if err != nil || hash(raw) != j.ConfigHash {
		return reasonCode("compose_changed")
	}
	if err = h.validateConfig(); err != nil {
		return err
	}
	if rollback {
		// If the broker died after writing the journal but before docker stop,
		// leave the still-serving previous process and its active requests alone.
		if c, err := h.inspect(ctx); err == nil && c.ID == j.ContainerID && c.Image == j.OldID && c.Config.Image == repository+"@"+j.Old {
			return atomicWrite(filepath.Join(h.config, "compose.override.yaml"), override(h.Service, j.Old))
		}
	}
	return h.pinAndRecreate(ctx, j, rollback)
}

func (h *host) pinAndRecreate(ctx context.Context, j *journal, rollback bool) error {
	pin := filepath.Join(h.config, "compose.override.yaml")
	current, err := os.ReadFile(pin)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, override(h.Service, j.Old)) && !(rollback && bytes.Equal(current, override(h.Service, j.Target))) {
		return ErrRejected
	}
	target := j.Target
	if rollback {
		target = j.Old
	}
	if !digestRE.MatchString(target) {
		return ErrRejected
	}
	if err = atomicWrite(pin, override(h.Service, target)); err != nil {
		return err
	}
	_, err = h.compose(ctx, "up", "-d", "--no-deps", "--no-build", "--pull", "never", "--force-recreate", h.Service)
	return err
}

func (h *host) verify(j *journal, rollback bool) error {
	digest, version := j.Target, j.Version
	if rollback {
		digest, version = j.Old, j.PreviousVersion
	}
	timeout := 90 * time.Second
	if rollback {
		timeout = 200 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	id, err := h.image(ctx, digest, version)
	if err != nil || (rollback && id != j.OldID) {
		return ErrRejected
	}
	stable := 0
	for ctx.Err() == nil {
		c, err := h.inspect(ctx)
		if err == nil && c.Image == id && c.Config.Image == repository+"@"+digest && c.RestartCount == 0 && (c.State.Health == nil || c.State.Health.Status == "healthy") {
			s, err := h.probe(ctx, false)
			if err == nil && s.Version == version && slices.Equal(s.Workers, j.Workers) {
				stable++
				if stable == 3 {
					return nil
				}
			} else {
				stable = 0
			}
		} else {
			stable = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return ctx.Err()
}
