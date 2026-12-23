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

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
	"github.com/Sparrived/auto-model-key-router/internal/metrics"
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
	root := t.TempDir()
	s.BindCPAWorkers(cpaworker.New(os.Getenv("AMKR_TEST_CPA_WORKER"), root))
	t.Cleanup(func() { s.Workers.Close() })
	const path = "/api/cpa-workers"
	list := callCPA(t, s, "GET", "/api/cpa-instances", "")
	if !strings.Contains(list.Body.String(), `"can_create_worker":true`) {
		t.Fatal("未开放创建")
	}
	rev := decodeCPAInstances(t, list).ConfigRevision
	body := fmt.Sprintf(`{"id":"local-test","config_revision":%q,"auto_start":true,"bind_provider":true}`, rev)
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
	created := callCPA(t, s, "POST", path, body)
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
	proxy := func(method, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("X-Forwarded-For", "192.0.2.1")
		r.Header.Set("X-Forwarded-Host", "admin.example.org")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if got := proxy("GET", "/api/cpa-accounts", "local-key"); got.Code != 200 || !strings.Contains(got.Body.String(), `"state":"stopped"`) {
		t.Fatalf("反代应显示真实状态：%d %s", got.Code, got.Body.String())
	}
	if got := proxy("POST", "/api/cpa-instances/demo/worker/stop", "local-key"); got.Code != 200 {
		t.Fatal(got.Code, got.Body.String())
	}
	if got := proxy("GET", "/api/logs", "local-key"); got.Code != 404 {
		t.Fatal("不应同时开启运维接口", got.Code)
	}
	for _, token := range []string{"", "wrong"} {
		if got := proxy("POST", action, token); got.Code != 401 {
			t.Fatal("托管操作必须鉴权", got.Code)
		}
	}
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
	raw, err := os.ReadFile(s.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.ConfigPath, []byte(strings.Replace(string(raw), "local-key", "", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := proxy("POST", action, ""); got.Code != 403 {
		t.Fatal("无主密钥时不得匿名控制进程", got.Code)
	}
}

// AMKR_TEST_CPA_WORKER 指向本次构建的真实 SDK 二进制。不读取本机账号或已有实例配置。
func TestRealCPAWorker(t *testing.T) {
	bin := os.Getenv("AMKR_TEST_CPA_WORKER")
	if bin == "" {
		t.Skip("未指定独立构建的 Worker")
	}
	s, base := workerFixture(t, bin)
	store, err := metrics.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Workers.Close(); store.Close() })
	s.WithQuotaHistory = func(f func(*metrics.Store)) { f(store) }
	usageKey := cpaUsageID("demo", base)
	s.enableNativeUsage(usageKey)
	s.StartCPAWorkers(t.Context())
	if st := s.Workers.Status("demo"); st.State != "running" {
		t.Fatalf("未就绪 %+v", st)
	}
	if v, _ := s.usagePolls.Load(usageKey); v.(cpaPollState).status != "active" {
		t.Fatal("未收到真实 SDK Worker 启动心跳")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	for _, tc := range []struct {
		path, key string
		code      int
	}{{"/v1/models", "", 401}, {"/v1/models", strings.Repeat("k", 32), 200}, {"/v8/management/config", strings.Repeat("m", 32), 200}, {"/v8/management/observability/usage/queue?count=1", strings.Repeat("m", 32), 403}} {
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
	const root = "/api/cpa-instances/demo/worker/"
	if got := localWorkerCall(s, "GET", root+"diagnostics", ""); got.Code != 200 || !strings.Contains(got.Body.String(), `"healthy":true`) {
		t.Fatal("真实 Worker 诊断失败", got.Code)
	}
	if got := localWorkerCall(s, "POST", "/api/cpa-instances/demo/credentials/import", `{"name":"model-fixture.json","credential":{"type":"claude","email":"fixture@example.invalid","access_token":"not-a-real-token"}}`); got.Code != 200 {
		t.Fatal("模拟凭据导入失败", got.Code)
	}
	if got := workerRequest(s, root+"restart"); got.Code != 200 {
		t.Fatal("加载临时凭据失败", got.Code)
	}
	var catalog struct {
		Models   []string `json:"models"`
		Revision string   `json:"config_revision"`
	}
	// 管理面先就绪，SDK 的初次目录同步可能稍后才完成。
	for deadline := time.Now().Add(5 * time.Second); ; {
		w := localWorkerCall(s, "GET", root+"models", "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &catalog) != nil {
			t.Fatal("真实 SDK 模型发现失败", w.Code)
		}
		if len(catalog.Models) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("真实 SDK 模型目录未就绪")
		}
		time.Sleep(100 * time.Millisecond)
	}
	importModels := func(ids []string) int {
		body, _ := json.Marshal(workerImport{Models: ids, Prefix: "local-", Revision: catalog.Revision, Bind: true})
		return localWorkerCall(s, "POST", root+"models/import", string(body)).Code
	}
	model := catalog.Models[0]
	if importModels([]string{"not-in-catalog"}) != 409 || importModels([]string{model, model}) != 409 || importModels([]string{model}) != 200 {
		t.Fatal("目录复验、冲突回滚或单项导入失败")
	}
	data, err := s.managementConfigData()
	if err != nil || data.Lookup("models").Lookup("local-"+model) == nil || data.Lookup("providers").Lookup("demo").Lookup("keys").Lookup("worker").Lookup("enabled").Bool {
		t.Fatal("导入结果错误或擅自启用推理")
	}
	for _, action := range []string{"restart", "stop"} {
		w := workerRequest(s, "/api/cpa-instances/demo/worker/"+action)
		var st cpaworker.Status
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &st) != nil || st.State != map[string]string{"restart": "running", "stop": "stopped"}[action] {
			t.Fatalf("%s: %s", action, w.Body.String())
		}
	}
}

func TestWorkerBindingPreservesProvider(t *testing.T) {
	data, _ := canonical.ParseString(`{"providers":{"mine":{"base_url":"http://127.0.0.1:18317","keys":{"existing":{"api_key":"key","enabled":false}}}}}`)
	spec := cpaworker.Spec{ID: "demo", Port: 18317, APIKey: "key"}
	if err := bindWorkerModels(data, spec, workerImport{Models: []string{"model"}}); err != nil {
		t.Fatal(err)
	}
	target := data.Lookup("models").Lookup("model").Lookup("targets").Arr[0]
	if target.Lookup("provider").StringValue() != "mine" || target.Lookup("key").StringValue() != "existing" {
		t.Fatal("没有复用匹配的供应商与 Key")
	}
}
