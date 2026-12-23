package cpaworker

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

type releaseFixture struct {
	t                     *testing.T
	version, data, digest string
	onDownload            func()
}

func (f releaseFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: 200, Header: make(http.Header)}
	name := componentName(f.version)
	switch r.URL.String() {
	case updatecheck.GitHubLatestReleaseAPI:
		digest := f.digest
		if digest == "" {
			digest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(f.data)))
		}
		resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"tag_name":"v%s","assets":[{"name":"amkr_test"},{"name":%q,"digest":%q,"browser_download_url":"http://invalid.local"}]}`, f.version, name, digest)))
	case updatecheck.GitHubReleasesURL + "/download/v" + f.version + "/" + name:
		if f.onDownload != nil {
			f.onDownload()
		}
		resp.Body = io.NopCloser(strings.NewReader(f.data))
	default:
		f.t.Fatalf("访问了非预期地址 %s", r.URL)
	}
	return resp, nil
}

func componentTestManager(t *testing.T) (*Manager, func(string, bool) string) {
	t.Helper()
	m := New(filepath.Join(t.TempDir(), "worker.exe"), t.TempDir())
	m.stablePeriod = 40 * time.Millisecond
	return m, fixtureBuilder(t)
}

func TestComponentUpdateRollback(t *testing.T) {
	m, build := componentTestManager(t)
	binary := build("8.1.35", false)
	f := releaseFixture{t: t, version: "8.0.0", data: binary}
	if st, err := m.component(t.Context(), "install", f); err != nil || !st.Installed || st.CanRollback || st.Version != f.version {
		t.Fatalf("首次安装: %+v %v", st, err)
	}
	f.version, f.data = "8.0.1", build("8.1.36", false)
	if st, err := m.component(t.Context(), "check", f); err != nil || st.UpdateAvailable == nil || !*st.UpdateAvailable || st.LatestVersion != f.version {
		t.Fatalf("检查: %+v %v", st, err)
	}
	if st, err := m.component(t.Context(), "install", f); err != nil || st.RollbackVersion != "8.0.0" || st.Version != f.version {
		t.Fatalf("升级: %+v %v", st, err)
	}
	if st, err := m.Component(t.Context(), "rollback"); err != nil || st.Version != "8.0.0" || st.RollbackVersion != f.version {
		t.Fatalf("回滚: %+v %v", st, err)
	}
	if data, err := os.ReadFile(m.binary); err != nil || string(data) != binary {
		t.Fatal("未恢复上一版")
	}
	_, installErr := m.component(t.Context(), "install", f)
	if m.QuarantinedVersion() != "8.1.36" || !errors.Is(installErr, ErrQuarantined) {
		t.Fatal("回滚版本未隔离")
	}
	if m.ClearQuarantine() != nil || m.QuarantinedVersion() != "" {
		t.Fatal("无法解除隔离")
	}
	manifest, err := m.inspectComponent()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.backup(manifest.Previous), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Component(t.Context(), "rollback"); err == nil {
		t.Fatal("不应使用失效备份")
	}
}

func TestComponentRefusesUntrustedAndBusy(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "worker"), t.TempDir())
	if err := os.WriteFile(m.binary, []byte("manual"), 0700); err != nil {
		t.Fatal(err)
	}
	f := releaseFixture{t: t, version: "8.0.0", data: "bad"}
	for _, f.digest = range []string{"missing", "sha256:" + strings.Repeat("a", 64)} {
		if _, err := m.component(t.Context(), "install", f); err == nil {
			t.Fatal("接收了未校验资产")
		}
	}
	f.digest = ""
	if _, err := m.component(t.Context(), "install", f); !errors.Is(err, ErrReleaseConflict) {
		t.Fatal("无构建信息的下载包不可执行", err)
	}
	f.data = fixtureBuilder(t)("8.1.36", false)
	f.onDownload = func() { m.instances["a"] = &instance{status: Status{State: "restarting"}} }
	if _, err := m.component(t.Context(), "install", f); !errors.Is(err, ErrComponentBusy) {
		t.Fatalf("下载期间重启应拒绝替换：%v", err)
	}
	if data, err := os.ReadFile(m.binary); err != nil || string(data) != "manual" {
		t.Fatal("旧版被覆盖")
	}
	if entries, err := os.ReadDir(filepath.Dir(m.binary)); err != nil || len(entries) != 1 {
		t.Fatalf("残留暂存物：%v, %v", entries, err)
	}
	source, _ := http.NewRequest("GET", "https://github.com/test", nil)
	for _, url := range []string{"https://example.com/payload", "http://release-assets.githubusercontent.com/payload"} {
		dest, _ := http.NewRequest("GET", url, nil)
		if componentRedirect(dest, []*http.Request{source}) == nil {
			t.Fatal("未拒绝非官方重定向")
		}
	}
}
