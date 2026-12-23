package composeupdate

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

var testOld = "sha256:" + strings.Repeat("c", 64)
var testNext = "sha256:" + strings.Repeat("d", 64)

func TestExamplePolicyIsDeployable(t *testing.T) {
	f, err := os.ReadFile("../../deploy/compose-update/compose.example.json")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(strings.ReplaceAll(string(f), "REPLACE_CURRENT_MANIFEST", strings.TrimPrefix(testOld, "sha256:")))
	p := policy{Project: "amkr-lab", Service: "amkr", Volume: "amkr-lab-data", ConfigHash: hash(raw)}
	if !p.validCompose(raw) {
		t.Fatal("example rejected")
	}
	unsafe := []byte(strings.Replace(string(raw), `"read_only": true`, `"read_only": true,"env_file":"/data/untrusted"`, 1))
	p.ConfigHash = hash(unsafe)
	if p.validCompose(unsafe) {
		t.Fatal("unexpected env file allowed")
	}
}

func TestLocalTransportCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type result struct {
		peer *syscall.Ucred
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			ch <- result{nil, err}
			return
		}
		defer c.Close()
		cred, err := peer(c)
		ch <- result{cred, err}
	}()
	conn, err := connect(t.Context(), path)
	if conn != nil {
		conn.Close()
	}
	r := <-ch
	if r.err != nil || int(r.peer.Pid) != os.Getpid() || int(r.peer.Uid) != os.Getuid() {
		t.Fatalf("peer mismatch %+v", r)
	}
	if (os.Geteuid() == 0) != (err == nil) {
		t.Fatal("non-root socket must be rejected", err)
	}
}

func TestRegistryBindsDigestToConfig(t *testing.T) {
	raw := []byte(`{"schemaVersion":2,"config":{"digest":"` + testOld + `"}}`)
	approved := "sha256:" + hash(raw)
	fetch := func(_ context.Context, url, token string) ([]byte, error) {
		switch url {
		case githubAPI + "8.1.2":
			return []byte(`{"tag_name":"v8.1.2","published_at":"2026-01-01T00:00:00Z"}`), nil
		case authURL:
			return []byte(`{"token":"anonymous"}`), nil
		case registry + "manifests/8.1.2":
			return []byte(`{"schemaVersion":2,"manifests":[{"digest":"` + approved + `","platform":{"os":"linux","architecture":"amd64"}}]}`), nil
		case registry + "manifests/" + approved:
			return raw, nil
		default:
			t.Fatalf("unexpected endpoint %s", url)
			return nil, ErrRejected
		}
	}
	if id, err := registryTarget(t.Context(), "8.1.2", approved, "amd64", fetch); err != nil || id != testOld {
		t.Fatal(id, err)
	}
	raw = append(raw, ' ')
	if _, err := registryTarget(t.Context(), "8.1.2", approved, "amd64", fetch); err == nil {
		t.Fatal("tampered manifest accepted")
	}
}

func TestApprovedPlan(t *testing.T) {
	p := policy{Project: "demo", Service: "amkr", Port: 8000, Volume: "demo-data", Releases: map[string]release{"8.1.1": {Digest: testOld}, "8.1.2": {Digest: testNext, CompatibleFrom: []string{"8.1.1"}}}}
	if !p.permits("8.1.1", "8.1.2", testOld) {
		t.Fatal("approved patch")
	}
	if p.permits("8.1.1", "8.1.2", testNext) || p.permits("8.1.2", "8.1.1", testNext) || p.permits("8.1.1", "8.1.3", testOld) {
		t.Fatal("drift, downgrade or unknown target accepted")
	}
	p.Releases["8.1.2"] = release{Digest: testNext}
	if p.permits("8.1.1", "8.1.2", testOld) {
		t.Fatal("unknown data migration")
	}
}

func TestRegistryPlatform(t *testing.T) {
	payload := []byte(`{"schemaVersion":2,"manifests":[{"digest":"` + testNext + `","platform":{"os":"linux","architecture":"amd64"}}]}`)
	if _, err := selectDigest(payload, "arm64"); err == nil {
		t.Fatal("unsupported arch")
	}
	if got, err := selectDigest(payload, "amd64"); err != nil || got != testNext {
		t.Fatal(got, err)
	}
}

func TestPinnedRecreate(t *testing.T) {
	dir := t.TempDir()
	p := policy{Service: "amkr", Project: "demo"}
	j := journal{Old: testOld, Target: testNext, ConfigHash: hash([]byte("{}"))}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.override.yaml"), override(p.Service, testOld), 0600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	h := host{policy: p, config: dir, run: func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		calls = append(calls, cmd+" "+strings.Join(args, " "))
		return nil, nil
	}}
	for _, rollback := range []bool{false, true} {
		if err := h.pinAndRecreate(t.Context(), &j, rollback); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "compose.override.yaml"))
		want := testNext
		if rollback {
			want = testOld
		}
		if err != nil || string(got) != string(override("amkr", want)) {
			t.Fatal("persistent pin", err, string(got))
		}
		last := calls[len(calls)-1]
		if !strings.HasSuffix(last, "up -d --no-deps --no-build --pull never --force-recreate amkr") {
			t.Fatal(last)
		}
	}
}

func TestSocketDeniesMissingIdentity(t *testing.T) {
	mux := &broker{}
	resp := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "http://local/v1/status", nil)
	mux.ServeHTTP(resp, r)
	if resp.Code != 403 {
		t.Fatal(resp.Code)
	}
}

// Insufficient to check UID alone: a Worker child in the same container has
// the same socket permissions but must not gain the host update capability.
func TestSocketRequiresCurrentInitPID(t *testing.T) {
	h := &host{config: "/mock", policy: policy{Project: "lab", Service: "amkr", Volume: "lab-data", Releases: map[string]release{"8.1.1": {Digest: testOld}}}}
	var c container
	c.ID = strings.Repeat("1", 64)
	c.State.Running = true
	c.State.Pid = 99
	c.Config.Image = repository + "@" + testOld
	c.Config.Labels = map[string]string{"com.docker.compose.project": "lab", "com.docker.compose.service": "amkr", "com.docker.compose.project.working_dir": "/mock", "com.docker.compose.project.config_files": "/mock/compose.yaml,/mock/compose.override.yaml", "org.opencontainers.image.version": "8.1.1"}
	c.HostConfig.ReadonlyRootfs = true
	c.HostConfig.NetworkMode = "host"
	if err := json.Unmarshal([]byte(`[{"type":"volume","name":"lab-data","source":"/var/lib/docker/volumes/lab-data/_data","destination":"/data","RW":true},{"type":"bind","source":"/run/amkr-update","destination":"/run/amkr-update"}]`), &c.Mounts); err != nil {
		t.Fatal(err)
	}
	h.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "ps" {
			return []byte(c.ID), nil
		}
		return json.Marshal(c)
	}
	e, err := openEngine(t.TempDir(), &simulation{}, true)
	if err != nil {
		t.Fatal(err)
	}
	b := broker{host: h, engine: e, gate: make(chan struct{}, 1)}
	for _, tc := range []struct {
		pid  int32
		want int
	}{{98, 403}, {99, 200}} {
		r := httptest.NewRequest("POST", "/v1/status", nil)
		r.Host = "local"
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(context.WithValue(r.Context(), peerKey{}, &syscall.Ucred{Pid: tc.pid, Uid: 10001}))
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("peer pid %d got %d", tc.pid, w.Code)
		}
	}
}

func TestRegistryMissing(t *testing.T) {
	_, err := registryTarget(t.Context(), "8.1.2", testNext, "amd64", func(context.Context, string, string) ([]byte, error) { return nil, errors.New("not found") })
	if err == nil {
		t.Fatal("unpublished image accepted")
	}
}

func TestRestartRevertsAccepted(t *testing.T) {
	dir := t.TempDir()
	fake := &simulation{}
	data, _ := json.Marshal(journal{Status: Status{Intent: intent, Phase: "accepted"}, Old: testOld, Target: testNext})
	if err := os.WriteFile(filepath.Join(dir, "state.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	e, err := openEngine(dir, fake, false)
	if err != nil || e.status().Phase != "rolled_back" || strings.Join(fake.calls, ",") != "rollback,old_ready" {
		t.Fatal(err, fake.calls)
	}
}
