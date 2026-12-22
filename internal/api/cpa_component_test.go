package api

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestComponentOperationsBoundary(t *testing.T) {
	s, _ := workerFixture(t, filepath.Join(t.TempDir(), "worker"))
	const path = "/api/cpa-worker-component"
	if w := localWorkerCall(s, "GET", path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"installed":false`) {
		t.Fatalf("初始组件状态：%d %s", w.Code, w.Body.String())
	}
	if w := callCPA(t, s, "POST", path+"/install", ""); w.Code != 403 {
		t.Fatal("非本机请求不得安装组件", w.Code)
	}
	if w := localWorkerCall(s, "POST", path+"/install", `{"url":"https://example.invalid"}`); w.Code != 422 {
		t.Fatal("不得接受自定义下载参数", w.Code)
	}
	s.OpsEnabled = false
	if w := localWorkerCall(s, "POST", path+"/rollback", ""); w.Code != 404 {
		t.Fatal("关闭运维后不应注册回滚接口", w.Code)
	}
}
