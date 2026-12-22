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
	return localWorkerCall(s, "POST", path, "")
}

func localWorkerCall(s *Server, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Authorization", "Bearer local-key")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestCreateWorker(t *testing.T) {
	s := cpaServer(t, `{}`)
	s.OpsEnabled = true
	root := t.TempDir()
	s.BindCPAWorkers(cpaworker.New(os.Getenv("AMKR_TEST_CPA_WORKER"), root))
	t.Cleanup(func() { s.Workers.Close() })
	const path = "/api/cpa-workers"
	list := localWorkerCall(s, "GET", "/api/cpa-instances", "")
	if !strings.Contains(list.Body.String(), `"can_create_worker":true`) {
		t.Fatal("未开放创建")
	}
	rev := decodeCPAInstances(t, list).ConfigRevision
	body := fmt.Sprintf(`{"id":"local-test","config_revision":%q,"auto_start":true,"bind_provider":true}`, rev)
	if got := callCPA(t, s, "POST", path, body); got.Code != 403 {
		t.Fatal(got.Code)
	}
	for _, invalid := range []string{strings.Replace(body, "local-test", "../outside", 1), strings.Replace(body, `"id":`, `"binary":"bad","id":`, 1)} {
		if got := localWorkerCall(s, "POST", path, invalid); got.Code != 422 {
			t.Fatal(got.Code)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "old"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := localWorkerCall(s, "POST", path, strings.Replace(body, "local-test", "old", 1)); got.Code != 409 {
		t.Fatal("未拒绝遗留凭据目录")
	}
	created := localWorkerCall(s, "POST", path, body)
	if created.Code != 200 {
		t.Fatal(created.Code, created.Body.String())
	}
	if got := localWorkerCall(s, "POST", path, body); got.Code != 409 {
		t.Fatal("未拒绝过期配置版本")
	}
	data, err := s.managementConfigData()
	if err != nil {
		t.Fatal(err)
	}
	row := data.Lookup("cpa_instances").Lookup("local-test")
	key := row.Lookup("worker_api_key").StringValue()
	mgmt := row.Lookup("management_key").StringValue()
	provider := data.Lookup("providers").Lookup("local-test")
	if enabled, ok := provider.Lookup("keys").Lookup("worker").Lookup("enabled").AsBool(); !ok || enabled {
		t.Fatal("未启动的实例不能默认启用推理密钥")
	}
	if len(key) != 64 || len(mgmt) != 64 || key == mgmt || provider.Lookup("keys").Lookup("worker").Lookup("api_key").StringValue() != key || provider.Lookup("base_url").StringValue() != row.Lookup("base_url").StringValue() {
		t.Fatal("生成密钥或原子绑定失败")
	}
	for _, resp := range []*httptest.ResponseRecorder{created, localWorkerCall(s, "GET", "/api/cpa-instances", "")} {
		if strings.Contains(resp.Body.String(), key) || strings.Contains(resp.Body.String(), mgmt) {
			t.Fatal("响应泄露密钥")
		}
	}
	if s.Workers.Status("local-test").State != "stopped" {
		t.Fatal("创建不应隐式启动")
	}
	if os.Getenv("AMKR_TEST_CPA_WORKER") != "" {
		if got := workerRequest(s, "/api/cpa-instances/local-test/worker/start"); got.Code != 200 {
			t.Fatal(got.Code, got.Body.String())
		}
	}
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
