package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
)

func workerFixture(t *testing.T, binary string) (*Server, string) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + l.Addr().String()
	l.Close()
	s := cpaServer(t, fmt.Sprintf(`{"demo":{"worker":true,"auto_start":true,"base_url":%q,"management_key":%q,"worker_api_key":%q}}`, base, strings.Repeat("m", 32), strings.Repeat("k", 32)))
	s.OpsEnabled = true
	s.BindCPAWorkers(cpaworker.New(binary, filepath.Join(t.TempDir(), "workers")))
	t.Cleanup(func() { s.Workers.Close() })
	return s, base
}

func workerRequest(s *Server, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, nil)
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Authorization", "Bearer local-key")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestWorkerOperationsBoundary(t *testing.T) {
	s, base := workerFixture(t, "missing")
	const action = "/api/cpa-instances/demo/worker/start"
	if got := callCPA(t, s, "POST", action, ""); got.Code != 403 {
		t.Fatal(got.Code)
	}
	s.OpsEnabled = false
	if got := workerRequest(s, action); got.Code != 404 {
		t.Fatal(got.Code)
	}
	s.OpsEnabled = true
	if got := workerRequest(s, "/api/cpa-instances/other/worker/start"); got.Code != 409 {
		t.Fatal(got.Code)
	}
	rev := decodeCPAInstances(t, callCPA(t, s, "GET", "/api/cpa-instances", "")).ConfigRevision
	prefix := `{"config_revision":"` + rev + `","instances":`
	for _, body := range []string{prefix + `{}}`, prefix + `{"demo":{"worker":true,"base_url":"http://127.0.0.1:1"}}}`} {
		if w := callCPA(t, s, "PUT", "/api/cpa-instances", body); w.Code != 422 {
			t.Fatal(w.Code)
		}
	}
	body := fmt.Sprintf(prefix+`{"demo":{"worker":true,"base_url":%q,"label":"updated","collect_usage":true}}}`, base)
	w := callCPA(t, s, "PUT", "/api/cpa-instances", body)
	if w.Code != 200 || strings.Contains(w.Body.String(), "management_key") || strings.Contains(w.Body.String(), "worker_api_key") {
		t.Fatal("托管清单保存或脱敏失败", w.Code)
	}
	if w := workerRequest(s, action); w.Code != 409 || !strings.Contains(w.Body.String(), "路径无效") {
		t.Fatal("保存后托管配置丢失或未拒绝非法路径", w.Code)
	}
}

// AMKR_TEST_CPA_WORKER 指向本次构建的真实 SDK 二进制。不读取本机账号或已有实例配置。
func TestRealCPAWorker(t *testing.T) {
	bin := os.Getenv("AMKR_TEST_CPA_WORKER")
	if bin == "" {
		t.Skip("未指定独立构建的 Worker")
	}
	s, base := workerFixture(t, bin)
	s.StartCPAWorkers(t.Context())
	if st := s.Workers.Status("demo"); st.State != "running" {
		t.Fatalf("未就绪 %+v", st)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	for _, tc := range []struct {
		path, key string
		code      int
	}{{"/v1/models", "", 401}, {"/v1/models", strings.Repeat("k", 32), 200}, {"/v8/management/config", strings.Repeat("m", 32), 200}, {"/v8/management/observability/usage/queue?count=1", strings.Repeat("m", 32), 200}} {
		r, _ := http.NewRequest("GET", base+tc.path, nil)
		if tc.key != "" {
			r.Header.Set("Authorization", "Bearer "+tc.key)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.code {
			t.Fatalf("%s: %d", tc.path, resp.StatusCode)
		}
	}
	if report := listCPAAccounts(t, s); len(report.Instances) != 1 || !report.Instances[0].OK {
		t.Fatal("账号页读取真实 Worker 失败")
	}
	for _, action := range []string{"restart", "stop"} {
		w := workerRequest(s, "/api/cpa-instances/demo/worker/"+action)
		var st cpaworker.Status
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &st) != nil || st.State != map[string]string{"restart": "running", "stop": "stopped"}[action] {
			t.Fatalf("%s: %s", action, w.Body.String())
		}
	}
}
