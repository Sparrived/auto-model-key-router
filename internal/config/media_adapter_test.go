package config

import (
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/mediaadapter"
)

func TestMediaAdapterConfigParseValidateAndDefaults(t *testing.T) {
	oldRaw := canonicalMust(t, `{
		"config_version": 4,
		"local_api_key": "k",
		"providers": {"p1": {"base_url": "https://p1.example.test", "keys": {"k1": {"api_key": "sk1"}}}},
		"models": {"m1": {"targets": [{"provider": "p1", "key": "k1", "upstream_model": "up1"}]}}
	}`)
	oldCfg, err := FromDict(oldRaw)
	if err != nil {
		t.Fatalf("旧配置加载失败: %v", err)
	}
	if oldCfg.Providers[0].MediaAdapter != nil || oldCfg.Models[0].Keys[0].MediaAdapter != nil {
		t.Fatal("未配置 media_adapter 时必须保持 nil（系统默认 native）")
	}

	raw := canonicalMust(t, `{
		"config_version": 4,
		"local_api_key": "k",
		"custom_top_field": {"keep": 1},
		"providers": {
			"p1": {
				"base_url": "https://p1.example.test",
				"media_adapter": {"image_generation": "chat_completions", "image_edit": "chat_completions", "profile": "flow"},
				"keys": {"k1": {"api_key": "sk1"}}
			},
			"p2": {
				"base_url": "https://p2.example.test",
				"keys": {"k2": {"api_key": "sk2"}}
			}
		},
		"models": {
			"m1": {
				"custom_model_field": "keep-me",
				"targets": [
					{"provider": "p1", "key": "k1", "upstream_model": "up1"},
					{"provider": "p2", "key": "k2", "upstream_model": "up2", "media_adapter": {"image_edit": "native", "video_generation": "chat_completions"}},
					{"provider": "p1", "key": "k1", "upstream_model": "up3", "name": "slot", "media_adapter": {"image_edit": null}}
				]
			}
		}
	}`)
	cfg, err := FromDict(raw)
	if err != nil {
		t.Fatal(err)
	}
	p1 := cfg.ProviderByID("p1")
	p2 := cfg.ProviderByID("p2")
	if p1 == nil || p2 == nil || p1.MediaAdapter == nil {
		t.Fatal("ProviderByID / MediaAdapter 解析错误")
	}
	m := cfg.Models[0]
	eff0, _ := mediaadapter.Resolve(p1.MediaAdapter, m.Keys[0].MediaAdapter)
	if m.Keys[0].MediaAdapter != nil || m.Keys[0].CredentialName != "k1" || eff0.ImageEdit != "chat_completions" {
		t.Fatalf("target 未配置时应为 nil 并继承供应商: %+v eff=%+v", m.Keys[0], eff0)
	}
	// 第二目标显式 image_edit native 覆盖供应商 chat，但 video_generation 自己配了 chat。
	eff1, err := p2MediaResolve(p2, m.Keys[1])
	if err != nil {
		t.Fatal(err)
	}
	if eff1.ImageEdit != "native" || eff1.VideoGeneration != "chat_completions" || eff1.ImageGeneration != "native" {
		t.Fatalf("跨供应商目标独立协议错误: %+v", eff1)
	}
	// 第三个目标 image_edit 为 null（清除/继承）且省略其他字段 -> 继承供应商 p1 chat。
	eff2, _ := mediaadapter.Resolve(p1.MediaAdapter, m.Keys[2].MediaAdapter)
	if eff2.ImageEdit != "chat_completions" {
		t.Fatalf("target image_edit=null 应继承供应商 chat: %+v", eff2)
	}

	// 原始 canonical 数据经迁移与 FromDict 后未知字段不丢失。
	migrated, err := MigrateConfigData(raw)
	if err != nil {
		t.Fatal(err)
	}
	if migrated.Lookup("custom_top_field").Lookup("keep").StringValue() != "1" {
		t.Fatal("迁移丢失顶层未知字段")
	}
	if migrated.Lookup("models").Lookup("m1").Lookup("custom_model_field").StringValue() != "keep-me" {
		t.Fatal("迁移丢失模型未知字段")
	}

	// 非法枚举在 FromDict 阶段直接报错（不落盘）。
	bad := canonicalMust(t, `{"config_version":4,"local_api_key":"k","providers":{"p":{"base_url":"https://x.test","media_adapter":{"image_edit":"invalid"},"keys":{"k":{"api_key":"s"}}}}}`)
	if _, err := FromDict(bad); err == nil {
		t.Fatal("非法枚举必须被拒绝")
	}
}

func TestRouterConfigExampleLoadsWithMediaAdapter(t *testing.T) {
	data, err := LoadConfigData("../../router-config.example.json")
	if err != nil {
		t.Fatalf("读取示例配置失败: %v", err)
	}
	cfg, err := FromDict(data)
	if err != nil {
		t.Fatalf("示例配置校验失败: %v", err)
	}
	provider := cfg.ProviderByID("chat-media-example")
	if provider == nil || provider.MediaAdapter == nil {
		t.Fatal("示例配置缺少 media_adapter 演示供应商")
	}
	eff, err := mediaadapter.Resolve(provider.MediaAdapter, nil)
	if err != nil || eff.ImageEdit != "chat_completions" || eff.Profile != "flow" {
		t.Fatalf("示例配置 media_adapter 生效值异常: %+v err=%v", eff, err)
	}
}

func p2MediaResolve(p *ProviderConfig, k KeyConfig) (mediaadapter.EffectiveConfig, error) {
	return mediaadapter.Resolve(p.MediaAdapter, k.MediaAdapter)
}

func canonicalMust(t *testing.T, raw string) *canonical.Value {
	t.Helper()
	v, err := canonical.ParseString(raw)
	if err != nil {
		t.Fatalf("解析测试 JSON 失败: %v", err)
	}
	return v
}
