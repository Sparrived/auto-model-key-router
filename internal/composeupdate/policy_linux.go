package composeupdate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

const (
	repository = "ghcr.io/sparrived/auto-model-key-router"
	configRoot = "/etc/amkr-compose-update"
	stateRoot  = "/var/lib/amkr-compose-update"
)

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var hashRE = regexp.MustCompile(`^[a-f0-9]{64}$`)
var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

type release struct {
	Digest         string   `json:"digest"`
	CompatibleFrom []string `json:"compatible_from"`
}
type policy struct {
	Enabled    bool               `json:"enabled"`
	Project    string             `json:"project"`
	Service    string             `json:"service"`
	Volume     string             `json:"volume"`
	Port       int                `json:"port"`
	Platform   string             `json:"platform"`
	ConfigHash string             `json:"compose_sha256"`
	Releases   map[string]release `json:"releases"`
}

func hash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func (p policy) permits(old, next, digest string) bool {
	target := p.Releases[next]
	if !patch(old, next) || !digestRE.MatchString(digest) || p.Releases[old].Digest != digest || target.Digest == digest || !digestRE.MatchString(target.Digest) {
		return false
	}
	for _, version := range target.CompatibleFrom {
		if version == old {
			return true
		}
	}
	return false
}

// Do not follow links into the application volume. Administrators own every
// ancestor and must not delegate writes through group or world permissions.
func trusted(path string, dir bool) error {
	for {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 || (dir && !info.IsDir()) || (!dir && !info.Mode().IsRegular()) {
			return ErrRejected
		}
		if path == "/" {
			return nil
		}
		path = filepath.Dir(path)
		dir = true
	}
}

func strict(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(&struct{}{}) != io.EOF {
		return ErrRejected
	}
	return nil
}

func loadPolicy() (policy, error) {
	var p policy
	path := configRoot + "/policy.json"
	if err := trusted(path, false); err != nil {
		return p, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if strict(data, &p) != nil || !nameRE.MatchString(p.Project) || !nameRE.MatchString(p.Service) || !nameRE.MatchString(p.Volume) || p.Port < 1024 || p.Port > 65535 || !hashRE.MatchString(p.ConfigHash) || p.Platform != "linux/"+runtime.GOARCH || len(p.Releases) == 0 {
		return p, ErrRejected
	}
	for v, r := range p.Releases {
		if !versionRE.MatchString(v) || !digestRE.MatchString(r.Digest) {
			return p, ErrRejected
		}
	}
	return p, nil
}

func override(service, digest string) []byte {
	return []byte(fmt.Sprintf("services:\n  %s:\n    image: %s@%s\n", service, repository, digest))
}

// Supported topology is deliberately small. Neither compose nor Docker ever
// receives a caller-provided file, project, image or flag. JSON is a YAML subset;
// accepting only this subset also excludes includes, anchors and arbitrary env files.
type spec struct {
	Name     string `json:"name"`
	Services map[string]struct {
		Image           string            `json:"image"`
		NetworkMode     string            `json:"network_mode"`
		ReadOnly        bool              `json:"read_only"`
		Environment     map[string]string `json:"environment"`
		Volumes         []string          `json:"volumes"`
		GroupAdd        []string          `json:"group_add"`
		Restart         string            `json:"restart"`
		ContainerName   string            `json:"container_name"`
		Command         []string          `json:"command"`
		Logging         json.RawMessage   `json:"logging"`
		Healthcheck     json.RawMessage   `json:"healthcheck"`
		Labels          map[string]string `json:"labels"`
		StopGracePeriod string            `json:"stop_grace_period"`
		CapDrop         []string          `json:"cap_drop"`
		SecurityOpt     []string          `json:"security_opt"`
	} `json:"services"`
	Volumes map[string]struct {
		External bool `json:"external"`
	} `json:"volumes"`
}

func (p policy) validCompose(raw []byte) bool {
	var spec spec
	if hash(raw) != p.ConfigHash || bytes.ContainsRune(raw, '$') || strict(raw, &spec) != nil || spec.Name != p.Project || len(spec.Services) != 1 || len(spec.Volumes) != 1 || !spec.Volumes[p.Volume].External {
		return false
	}
	s, ok := spec.Services[p.Service]
	if !ok || s.NetworkMode != "host" || !s.ReadOnly || len(s.Volumes) != 2 || len(s.GroupAdd) != 1 || s.GroupAdd[0] != "10001" || s.Restart != "unless-stopped" || !strings.HasPrefix(s.Image, repository+"@") || !digestRE.MatchString(strings.TrimPrefix(s.Image, repository+"@")) || s.Environment["XDG_CACHE_HOME"] != "/data" || s.Environment["TMPDIR"] != "/data" {
		return false
	}
	mounts := map[string]bool{}
	for _, m := range s.Volumes {
		mounts[m] = true
	}
	if !mounts[p.Volume+":/data"] || !mounts["/run/amkr-update:/run/amkr-update:ro"] {
		return false
	}
	if len(s.Command) > 0 && (s.Command[0] != "amkr" && s.Command[0] != "/usr/local/bin/amkr") {
		return false
	}
	for _, opt := range s.SecurityOpt {
		if opt != "no-new-privileges:true" {
			return false
		}
	}
	return true
}

func (h *host) validateConfig() error {
	current, err := loadPolicy()
	if err != nil {
		return err
	}
	a, _ := json.Marshal(current)
	b, _ := json.Marshal(h.policy)
	if !bytes.Equal(a, b) {
		return reasonCode("policy_changed")
	}
	for _, name := range []string{"compose.yaml", "compose.override.yaml"} {
		if err := trusted(filepath.Join(h.config, name), false); err != nil {
			return err
		}
	}
	files, err := os.ReadDir(h.config)
	if err != nil {
		return err
	}
	for _, file := range files {
		switch file.Name() {
		case "compose.yaml", "compose.override.yaml", "policy.json":
		default:
			return reasonCode("unexpected_config_file")
		}
	}
	raw, err := os.ReadFile(filepath.Join(h.config, "compose.yaml"))
	if err != nil || !h.policy.validCompose(raw) {
		return reasonCode("unsupported_compose")
	}
	return nil
}
