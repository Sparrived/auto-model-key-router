package composeupdate

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

const registry = "https://ghcr.io/v2/sparrived/auto-model-key-router/"
const authURL = "https://ghcr.io/token?service=ghcr.io&scope=repository:sparrived/auto-model-key-router:pull"
const githubAPI = "https://api.github.com/repos/Sparrived/auto-model-key-router/releases/tags/v"

type fetch func(context.Context, string, string) ([]byte, error)

// All URLs are fixed, apart from strictly validated version/digest suffixes.
// No redirects, proxy credentials, private registry, or GitHub token.
func remote(ctx context.Context, url, token string) ([]byte, error) {
	c := http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		if !strings.HasPrefix(url, registry) {
			return nil, ErrRejected
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	}
	resp, err := c.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, ErrRejected
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if err != nil || len(data) > 2<<20 {
		return nil, ErrRejected
	}
	return data, nil
}

type descriptor struct {
	Digest   string                                     `json:"digest"`
	Platform struct{ OS, Architecture, Variant string } `json:"platform"`
}

func selectDigest(raw []byte, arch string) (string, error) {
	var index struct {
		SchemaVersion int
		Manifests     []descriptor
	}
	if json.Unmarshal(raw, &index) != nil || index.SchemaVersion != 2 {
		return "", ErrRejected
	}
	digest := ""
	for _, m := range index.Manifests {
		p := m.Platform
		if p.OS != "linux" || p.Architecture != arch || (p.Variant != "" && !(arch == "arm64" && p.Variant == "v8")) {
			continue
		}
		if digest != "" || !digestRE.MatchString(m.Digest) {
			return "", ErrRejected
		}
		digest = m.Digest
	}
	if digest == "" {
		return "", ErrRejected
	}
	return digest, nil
}

// Pin a platform manifest, not a mutable tag or the multi-platform index.
// An unindexed manifest cannot prove platform during a dry run, so is rejected.
func registryTarget(ctx context.Context, version, approved, arch string, get fetch) (string, error) {
	if !versionRE.MatchString(version) || !digestRE.MatchString(approved) {
		return "", ErrRejected
	}
	data, err := get(ctx, githubAPI+version, "")
	var latest struct {
		Tag               string `json:"tag_name"`
		Draft, Prerelease bool
		Published         string `json:"published_at"`
	}
	if err != nil || json.Unmarshal(data, &latest) != nil || latest.Tag != "v"+version || latest.Draft || latest.Prerelease || latest.Published == "" {
		return "", reasonCode("release_missing")
	}
	data, err = get(ctx, authURL, "")
	var tok struct{ Token string }
	if err != nil || json.Unmarshal(data, &tok) != nil || tok.Token == "" {
		return "", reasonCode("registry_unavailable")
	}
	raw, err := get(ctx, registry+"manifests/"+version, tok.Token)
	if err != nil {
		return "", reasonCode("image_missing")
	}
	var manifest struct {
		SchemaVersion int
		Config        descriptor
		Manifests     []descriptor
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 2 {
		return "", reasonCode("invalid_manifest")
	}
	if manifest.Manifests == nil {
		// Single manifests do not authenticate the platform without also
		// fetching the config blob. Do not report a speculative dry-run success.
		return "", reasonCode("platform_unknown")
	}
	digest, err := selectDigest(raw, arch)
	if err != nil || digest != approved {
		return "", reasonCode("platform_or_digest_mismatch")
	}
	raw, err = get(ctx, registry+"manifests/"+digest, tok.Token)
	manifest.Config.Digest = ""
	manifest.SchemaVersion = 0
	if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest.SchemaVersion != 2 {
		return "", reasonCode("image_missing")
	}
	if "sha256:"+hash(raw) != approved || !digestRE.MatchString(manifest.Config.Digest) {
		return "", reasonCode("digest_mismatch")
	}
	return manifest.Config.Digest, nil
}
