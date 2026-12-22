package api

import (
	"slices"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 仅暴露配置坐标和绑定，不序列化供应商配置、端点、能力缓存或密钥值。
type providerKeyView struct {
	ProviderID string           `json:"provider_id"`
	KeyName    string           `json:"key_name"`
	Enabled    bool             `json:"enabled"`
	Models     []string         `json:"models"`
	Freeze     *QuotaFreezeView `json:"freeze,omitempty"`
}

func providerKeyViews(data *canonical.Value, view cpaAccountsResponse) []providerKeyView {
	rows := []providerKeyView{}
	providers := data.Lookup("providers")
	if !providers.IsObject() {
		return rows
	}
	linked := make(map[string]bool)
	for _, instance := range view.Instances {
		for _, id := range instance.LinkedProviders {
			linked[id] = true
		}
	}
	// 订阅读取失败也有卡片；停用且未产生卡片的 Key 则保留在本清单。
	subscribed := make(map[[2]string]bool)
	for _, sub := range view.Subscriptions {
		subscribed[[2]string{sub.ProviderID, sub.KeyName}] = true
	}
	positions := make(map[[2]string]int)
	for _, id := range providers.Obj.Keys() {
		keys := providers.Lookup(id).Lookup("keys")
		if linked[id] || !keys.IsObject() {
			continue
		}
		for _, name := range keys.Obj.Keys() {
			coord := [2]string{id, name}
			if subscribed[coord] {
				continue
			}
			enabled := keys.Lookup(name).Lookup("enabled")
			positions[coord] = len(rows)
			rows = append(rows, providerKeyView{ProviderID: id, KeyName: name, Enabled: enabled == nil || enabled.Truthy(), Models: []string{}})
		}
	}
	for i, f := range view.Freezes {
		if pos, ok := positions[[2]string{f.ProviderID, f.KeyName}]; ok {
			rows[pos].Freeze = &view.Freezes[i]
		}
	}
	// KeyConfig.Name 可能是 target.name 或冲突消解后的别名，不能用它反查原始 Key。
	models := data.Lookup("models")
	if !models.IsObject() {
		return rows
	}
	for _, name := range models.Obj.Keys() {
		model := models.Lookup(name)
		id := firstNonEmpty(model.Lookup("id").StringValue(), name)
		for _, target := range model.Lookup("targets").Items() {
			coord := [2]string{strings.TrimSpace(target.Lookup("provider").StringValue()), strings.TrimSpace(target.Lookup("key").StringValue())}
			if pos, ok := positions[coord]; ok {
				rows[pos].Models = append(rows[pos].Models, id)
			}
		}
	}
	for i := range rows {
		slices.Sort(rows[i].Models)
		rows[i].Models = slices.Compact(rows[i].Models)
	}
	return rows
}
