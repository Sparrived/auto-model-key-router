package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestManagementAPIMediaAdapterPersistenceAndRevision(t *testing.T) {
	server, path := cascadeServer(t)
	rev := currentRevision(t, path)

	// 未配置 media_adapter 的供应商响应保持原形状（不带 media_adapter 键）。
	getBefore := callCascade(t, server, http.MethodGet, "/api/providers/prov-a", "")
	var beforeBody map[string]any
	_ = json.Unmarshal(getBefore.Body.Bytes(), &beforeBody)
	if _, has := beforeBody["provider"].(map[string]any)["media_adapter"]; has {
		t.Fatal("未配置 media_adapter 时响应不应多出该键")
	}

	// 1) 写入供应商 media_adapter -> 200、持久化、revision 变化、响应回显真实值。
	body := `{"config_revision":"` + rev + `","media_adapter":{"image_generation":"chat_completions","image_edit":"chat_completions","profile":"flow","response_parser":"auto","video_task_mode":"default"}}`
	rec := callCascade(t, server, http.MethodPut, "/api/providers/prov-a", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("写入 provider.media_adapter 失败: %d %s", rec.Code, rec.Body.String())
	}
	disk := readConfig(t, path)
	ma := nestedObject(t, disk, "providers", "prov-a", "media_adapter")
	if ma["image_edit"] != "chat_completions" || ma["profile"] != "flow" {
		t.Fatalf("落盘 media_adapter 不符: %v", ma)
	}
	revAfter := currentRevision(t, path)
	if revAfter == rev {
		t.Fatal("修改 media_adapter 必须改变 config_revision")
	}

	// 2) 只改 max_concurrency（不带 media_adapter）-> 不丢失已有 media_adapter。
	rec = callCascade(t, server, http.MethodPut, "/api/providers/prov-a", `{"config_revision":"`+revAfter+`","max_concurrency":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("更新 max_concurrency 失败: %s", rec.Body.String())
	}
	ma = nestedObject(t, readConfig(t, path), "providers", "prov-a", "media_adapter")
	if ma["image_edit"] != "chat_completions" {
		t.Fatal("无关字段更新丢失了 media_adapter")
	}

	// 3) 字段级合并：image_edit 显式改回 native 保留 image_generation 与 profile。
	revCur := currentRevision(t, path)
	rec = callCascade(t, server, http.MethodPut, "/api/providers/prov-a", `{"config_revision":"`+revCur+`","media_adapter":{"image_edit":"native"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并 media_adapter 失败: %d %s", rec.Code, rec.Body.String())
	}
	ma = nestedObject(t, readConfig(t, path), "providers", "prov-a", "media_adapter")
	if ma["image_edit"] != "native" || ma["image_generation"] != "chat_completions" || ma["profile"] != "flow" {
		t.Fatalf("media_adapter 字段级合并结果错误: %v", ma)
	}

	// 4) 非法枚举保存时明确报错（4xx）且不改变磁盘内容与 revision。
	beforeRev := currentRevision(t, path)
	for _, badBody := range []string{
		`{"config_revision":"` + beforeRev + `","media_adapter":{"image_edit":"bogus"}}`,
		`{"config_revision":"` + beforeRev + `","media_adapter":{"image_edit":"chat_completions","unknown":1}}`,
		`{"config_revision":"` + beforeRev + `","media_adapter":"chat_completions"}`,
	} {
		badRec := callCascade(t, server, http.MethodPut, "/api/providers/prov-a", badBody)
		if badRec.Code < 400 || badRec.Code >= 500 {
			t.Fatalf("非法 media_adapter 应返回 4xx，实得 %d: %s", badRec.Code, badRec.Body.String())
		}
	}
	if currentRevision(t, path) != beforeRev {
		t.Fatal("非法保存失败后 config_revision 不应改变")
	}

	// 5) config_revision 乐观锁冲突 -> 409，不覆盖他人改动。
	conflict := callCascade(t, server, http.MethodPut, "/api/providers/prov-a",
		`{"config_revision":"`+rev+`","media_adapter":null}`)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("旧 revision 应 409，实得 %d: %s", conflict.Code, conflict.Body.String())
	}

	// 6) 路由目标级 media_adapter：targets 对象字段通过校验、落盘、读回，显式 null 恢复继承。
	revRoute := currentRevision(t, path)
	routeBody := `{"config_revision":"` + revRoute + `","targets":[{"provider":"prov-a","key":"key-a","upstream_model":"vendor-banana","media_adapter":{"image_edit":"chat_completions","profile":"flow"}}]}`
	rRec := callCascade(t, server, http.MethodPut, "/api/routes/model-a", routeBody)
	if rRec.Code != http.StatusOK {
		t.Fatalf("写入目标 media_adapter 失败: %d %s", rRec.Code, rRec.Body.String())
	}
	gotRoute := callCascade(t, server, http.MethodGet, "/api/routes/model-a", "")
	var routeResp struct {
		Route struct {
			Targets []map[string]any `json:"targets"`
		} `json:"route"`
	}
	if err := json.Unmarshal(gotRoute.Body.Bytes(), &routeResp); err != nil {
		t.Fatal(err)
	}
	if routeResp.Route.Targets[0]["media_adapter"].(map[string]any)["image_edit"] != "chat_completions" ||
		routeResp.Route.Targets[0]["upstream_model"] != "vendor-banana" {
		t.Fatalf("读回目标 media_adapter 不符: %s", gotRoute.Body.String())
	}

	// 不传 media_adapter 改 upstream_model -> 保留目标覆盖；同时兼容目标上 enabled 布尔字段往返。
	revRoute2 := currentRevision(t, path)
	r2 := callCascade(t, server, http.MethodPut, "/api/routes/model-a",
		`{"config_revision":"`+revRoute2+`","targets":[{"provider":"prov-a","key":"key-a","upstream_model":"vendor-banana-v2","enabled":false}]}`)
	if r2.Code != http.StatusOK {
		t.Fatalf("二次更新路由失败: %s", r2.Body.String())
	}
	targetsRaw := nestedObject(t, readConfig(t, path), "models", "model-a")
	target0 := targetsRaw["targets"].([]any)[0].(map[string]any)
	if target0["media_adapter"].(map[string]any)["image_edit"] != "chat_completions" {
		t.Fatalf("不传 media_adapter 的路由更新不应丢失目标覆盖: %v", target0)
	}

	// 显式 media_adapter:null -> 清除目标覆盖（回到继承供应商），落盘不含该键。
	revRoute3 := currentRevision(t, path)
	r3 := callCascade(t, server, http.MethodPut, "/api/routes/model-a",
		`{"config_revision":"`+revRoute3+`","targets":[{"provider":"prov-a","key":"key-a","upstream_model":"vendor-banana-v2","media_adapter":null}]}`)
	if r3.Code != http.StatusOK {
		t.Fatalf("清除目标 media_adapter 失败: %s", r3.Body.String())
	}
	target0 = nestedObject(t, readConfig(t, path), "models", "model-a")["targets"].([]any)[0].(map[string]any)
	if _, has := target0["media_adapter"]; has {
		t.Fatalf("显式 null 后不应残留目标 media_adapter: %v", target0)
	}

	// 目标 media_adapter 非法枚举 / 非对象 -> 明确拒绝且不落盘。
	beforeRev = currentRevision(t, path)
	for _, badT := range []string{
		`{"provider":"prov-a","key":"key-a","upstream_model":"x","media_adapter":{"video_generation":"nope"}}`,
		`{"provider":"prov-a","key":"key-a","upstream_model":"x","media_adapter":"native"}`,
	} {
		recBad := callCascade(t, server, http.MethodPut, "/api/routes/model-a",
			`{"config_revision":"`+beforeRev+`","targets":[`+badT+`]}`)
		if recBad.Code < 400 || recBad.Code >= 500 {
			t.Fatalf("非法目标 media_adapter 应 4xx: %d %s", recBad.Code, recBad.Body.String())
		}
	}
	if currentRevision(t, path) != beforeRev {
		t.Fatal("非法目标保存失败后不应落盘")
	}

	// 7) 供应商整块 media_adapter:null 恢复系统默认 native（落盘与响应均清除）。
	revClear := currentRevision(t, path)
	recClear := callCascade(t, server, http.MethodPut, "/api/providers/prov-a", `{"config_revision":"`+revClear+`","media_adapter":null}`)
	if recClear.Code != http.StatusOK {
		t.Fatalf("清空供应商 media_adapter 失败: %s", recClear.Body.String())
	}
	pRaw := nestedObject(t, readConfig(t, path), "providers", "prov-a")
	if _, has := pRaw["media_adapter"]; has {
		t.Fatal("provider media_adapter:null 应删除配置块恢复默认")
	}
}

func TestMediaAdapterProbeRoutesDoNotTriggerPaidMediaGeneration(t *testing.T) {
	// configeditor.probeRouteModes 只含 openai/anthropic/responses：本测试通过管理接口保存 media_adapter
	// 验证保存过程不会调用 ProbeKeyCapability 或发任何生成请求。
	server, path := cascadeServer(t)
	probeCalled := false
	server.ProbeKeyCapability = func(provider *canonical.Value, keyName string, modes []string, timeout float64) (*canonical.Value, error) {
		probeCalled = true
		return canonical.NewObject(), nil
	}
	rev := currentRevision(t, path)
	rec := callCascade(t, server, http.MethodPut, "/api/providers/prov-a",
		`{"config_revision":"`+rev+`","media_adapter":{"image_generation":"chat_completions","image_edit":"chat_completions","video_generation":"chat_completions","profile":"flow"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存失败: %s", rec.Body.String())
	}
	if probeCalled {
		t.Fatal("保存媒体适配配置不应触发付费生成或能力探测请求")
	}
}
