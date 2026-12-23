package api

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestComponentOperationsBoundary(t *testing.T) {
	s, _ := workerFixture(t, filepath.Join(t.TempDir(), "worker"))
	const path = "/api/cpa-worker-component"
	if w := callCPA(t, s, "GET", path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"installed":false`) {
		t.Fatalf("初始组件状态：%d %s", w.Code, w.Body.String())
	}
	if w := callCPA(t, s, "POST", path+"/install", `{"url":"https://example.invalid"}`); w.Code != 422 {
		t.Fatal("不得接受自定义下载参数", w.Code)
	}
}
