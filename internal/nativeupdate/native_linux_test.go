package nativeupdate

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/selfupdate"
)

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStageChecksBinaryBeforeRunning(t *testing.T) {
	const script = "#!/bin/sh\nprintf 'amkr 8.1.2\\n'\n"
	for _, tc := range []struct {
		name, body, expected string
	}{
		{"not_amkr", script, script},
		{"tampered", script + "# changed", script},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := "8.1.2"
			c := autoupdate.Candidate{AssetVersion: version, Asset: selfupdate.AssetName(version, "linux", runtime.GOARCH), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(tc.expected)))}
			tr := fakeTransport(func(r *http.Request) (*http.Response, error) {
				body := tc.body
				switch r.URL.String() {
				case selfupdate.ChecksumsURL(version):
					body = c.Digest + "  " + c.Asset + "\n"
				case selfupdate.DownloadURL(version, c.Asset):
				default:
					t.Fatal(r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			dst := filepath.Join(t.TempDir(), "next")
			if err := stage(t.Context(), tr, c, dst); err == nil {
				t.Fatal("不能运行篡改、平台错误或伪装版本号的非 AMKR 文件")
			}
			if fi, e := os.Stat(dst); e == nil && fi.Mode()&0111 != 0 {
				t.Fatal("未经校验的暂存文件不能获得执行权限")
			}
		})
	}
}

func TestReadyRequiresCompleteEvidence(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"version":"8.1.2","draining":false,"ready":true,"workers":[],"active_requests":0}`, true},
		{`{"version":"8.1.1","draining":false,"ready":true,"workers":[],"active_requests":0}`, false},
		{`{"version":"8.1.2","ready":true,"workers":[],"active_requests":0}`, false},
		{`{"version":"8.1.2","draining":false,"ready":false,"workers":[],"active_requests":0}`, false},
		{`{"version":"8.1.2","draining":false,"ready":true,"active_requests":0}`, false},
	} {
		if _, ok := decodeProbe([]byte(tc.body), "8.1.2", false); ok != tc.ok {
			t.Fatal(tc.body)
		}
	}
}
