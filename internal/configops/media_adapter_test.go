package configops

import (
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestConfigOpsMediaAdapterPreservesFieldsAndOverrides(t *testing.T) {
	data, err := canonical.ParseString(`{
		"config_version": 4,
		"local_api_key": "k",
		"providers": {
			"p": {"base_url": "https://p.example.test", "keys": {"k1": {"api_key": "sk1"}}, "media_adapter": {"image_generation": "chat_completions", "image_edit": "chat_completions", "profile": "flow"}}
		},
		"models": {
			"m": {"aliases": ["a"], "targets": [
				{"provider": "p", "key": "k1", "upstream_model": "up-1", "enabled": true, "media_adapter": {"image_edit": "native"}}
			]}
		}
	}`)
	if err != nil {
		t.Fatal(err)
	}

	// 修改并发上限（不带 media_adapter）-> 保留供应商 media_adapter。
	zero := 0
	if _, err := UpdateProvider(data, "p", UpdateProviderOptions{MaxConcurrency: &zero}); err != nil {
		t.Fatal(err)
	}
	p := lookup(lookup(data, "providers"), "p")
	if lookup(p, "media_adapter").Lookup("image_generation").StringValue() != "chat_completions" {
		t.Fatal("UpdateProvider 未保留 media_adapter")
	}

	// 字段级合并：image_edit 设为 native 的同时保留 profile，随后传 image_edit=null 删除字段恢复继承。
	_, err = UpdateProvider(data, "p", UpdateProviderOptions{
		MediaAdapter:       canonicalMustValue(t, `{"image_edit":"native"}`),
		UpdateMediaAdapter: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ma := lookup(p, "media_adapter")
	if ma.Lookup("image_edit").StringValue() != "native" || ma.Lookup("image_generation").StringValue() != "chat_completions" {
		t.Fatalf("字段合并错误: %s", canonical.DumpsOrdered(ma))
	}
	if _, err := UpdateProvider(data, "p", UpdateProviderOptions{
		MediaAdapter:       canonicalMustValue(t, `{"image_edit":null}`),
		UpdateMediaAdapter: true,
	}); err != nil {
		t.Fatal(err)
	}
	ma = lookup(p, "media_adapter")
	if ma.Obj.Has("image_edit") {
		t.Fatal("media_adapter.image_edit=null 应删除该字段")
	}

	// target 更新：未传 media_adapter 时保留旧覆盖；显式 null 清除；其他 target 字段不丢。
	if _, err := UpdateModel(data, "m", UpdateModelOptions{
		Targets: []*canonical.Value{canonicalMustValue(t, `{"provider":"p","key":"k1","upstream_model":"up-2"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	t0 := ModelTargetsMust(t, data)[0]
	if t0.Lookup("media_adapter").Lookup("image_edit").StringValue() != "native" {
		t.Fatalf("仅改 upstream_model 时丢失了目标 media_adapter: %s", canonical.DumpsOrdered(t0))
	}

	if _, err := UpdateModel(data, "m", UpdateModelOptions{
		Targets: []*canonical.Value{canonicalMustValue(t, `{"provider":"p","key":"k1","upstream_model":"up-2","media_adapter":null}`)},
	}); err != nil {
		t.Fatal(err)
	}
	t0 = ModelTargetsMust(t, data)[0]
	if t0.Obj.Has("media_adapter") {
		t.Fatal("显式 media_adapter:null 应清除目标覆盖")
	}

	// 非法枚举写入报 422 且不污染原数据。
	before := canonical.DumpsOrdered(data)
	if _, err := UpdateModel(data, "m", UpdateModelOptions{
		Targets: []*canonical.Value{canonicalMustValue(t, `{"provider":"p","key":"k1","upstream_model":"up-2","media_adapter":{"image_edit":"bogus"}}`)},
	}); err == nil {
		t.Fatal("非法 target media_adapter 枚举应拒绝")
	}
	if canonical.DumpsOrdered(data) != before {
		t.Fatal("非法写入失败后 data 被部分修改")
	}

	// 导入导出：新模型经 MergeTransferableConfig 合流后 target.media_adapter 不丢。
	exportData := canonicalMustValue(t, `{
		"config_version": 4,
		"providers": {
			"exp": {"base_url": "https://exp.example.test", "keys": {"ek": {"api_key": "exp-secret"}}, "media_adapter": {"image_generation": "chat_completions", "profile": "flow"}}
		},
		"models": {
			"exp-model": {"targets": [{"provider": "exp", "key": "ek", "upstream_model": "exp-up", "media_adapter": {"image_edit": "native"}}]}
		}
	}`)
	transfer, err := TransferableConfig(exportData)
	if err != nil {
		t.Fatal(err)
	}
	current := canonicalMustValue(t, `{"config_version":4,"local_api_key":"k","providers":{},"models":{}}`)
	res, err := MergeTransferableConfig(current, transfer)
	if err != nil {
		t.Fatal(err)
	}
	if lookup(lookup(lookup(res.Config, "providers"), "exp"), "media_adapter").Lookup("image_generation").StringValue() != "chat_completions" {
		t.Fatal("导入新供应商丢失 provider.media_adapter")
	}
	mt := lookup(lookup(lookup(res.Config, "models"), "exp-model"), "targets")
	if !mt.IsArray() || mt.Len() != 1 || mt.Items()[0].Lookup("media_adapter").Lookup("image_edit").StringValue() != "native" {
		t.Fatalf("导入合流丢失 target.media_adapter: %s", canonical.DumpsOrdered(mt))
	}
}

func canonicalMustValue(t *testing.T, raw string) *canonical.Value {
	t.Helper()
	v, err := canonical.ParseString(raw)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	return v
}

func ModelTargetsMust(t *testing.T, data *canonical.Value) []*canonical.Value {
	t.Helper()
	m, err := RequireModel(data, "m")
	if err != nil {
		t.Fatal(err)
	}
	targets, err := ModelTargets(m)
	if err != nil {
		t.Fatal(err)
	}
	return targets.Arr
}
