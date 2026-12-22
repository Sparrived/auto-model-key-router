package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/configops"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
)

func (s *Server) registerWorkerTools(mux *http.ServeMux) []string {
	const base = "/api/cpa-instances/{instance_id}/worker/"
	paths := []string{"GET " + base + "diagnostics", "GET " + base + "models", "POST " + base + "models/import"}
	mux.HandleFunc(paths[0], s.workerDiagnostics)
	mux.HandleFunc(paths[1], s.workerModels)
	mux.HandleFunc(paths[2], s.importWorkerModels)
	return paths
}

func (s *Server) workerDiagnostics(w http.ResponseWriter, r *http.Request) {
	s.run(w, 200, func() (*canonical.Value, error) {
		if err := s.requireWorkerOps(r); err != nil {
			return nil, err
		}
		id := r.PathValue("instance_id")
		if _, ok := s.boundWorker(id); !ok {
			return nil, httpErrorf(404, "未绑定本机实例")
		}
		status := s.Workers.Status(id)
		result := map[string]any{"worker": status, "events": s.Workers.Events(id)}
		if status.State == "running" {
			result["healthy"] = s.Workers.Probe(r.Context(), id)
		}
		return canonicalFromAny(result)
	})
}

func workerBase(spec cpaworker.Spec) string { return fmt.Sprintf("http://127.0.0.1:%d", spec.Port) }

func (s *Server) discoverWorkerModels(r *http.Request, spec cpaworker.Spec) ([]string, error) {
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	client := cpaManagementClient{baseURL: workerBase(spec), key: spec.APIKey, http: s.Workers.Client(spec.ID, 5*time.Second)}
	if err := client.do(r.Context(), "GET", "/v1/models", nil, &payload); err != nil || payload.Data == nil {
		return nil, httpErrorf(502, "无法读取 Worker 模型目录，请检查实例状态和账号")
	}
	seen := map[string]bool{}
	models := []string{}
	for _, row := range payload.Data {
		id := strings.TrimSpace(row.ID)
		if id != "" && len(id) <= 256 && !strings.ContainsAny(id, "\x00\r\n") && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	sort.Strings(models)
	return models, nil
}

// 只复用端点与推理密钥均匹配的绑定，不修改用户维护的已有 Key。
func workerBinding(data *canonical.Value, spec cpaworker.Spec) (string, string) {
	providers := data.Lookup("providers")
	if providers.IsObject() {
		for _, name := range providers.Obj.Keys() {
			p := providers.Lookup(name)
			keys := p.Lookup("keys")
			if strings.TrimRight(p.Lookup("base_url").StringValue(), "/") != workerBase(spec) || !keys.IsObject() {
				continue
			}
			for _, key := range keys.Obj.Keys() {
				if keys.Lookup(key).Lookup("api_key").StringValue() == spec.APIKey {
					return name, key
				}
			}
		}
	}
	return "", ""
}

func (s *Server) workerModels(w http.ResponseWriter, r *http.Request) {
	s.run(w, 200, func() (*canonical.Value, error) {
		spec, err := s.runningWorker(r)
		if err != nil {
			return nil, err
		}
		models, err := s.discoverWorkerModels(r, spec)
		if err != nil {
			return nil, err
		}
		data, err := s.managementConfigData()
		if err != nil {
			return nil, err
		}
		provider, key := workerBinding(data, spec)
		return withRevision(data, objectOf(canonical.ObjectPair{Key: "models", Value: canonical.NewStringArray(models)}, canonical.ObjectPair{Key: "provider", Value: canonical.NewString(provider)}, canonical.ObjectPair{Key: "key", Value: canonical.NewString(key)}))
	})
}

type workerImport struct {
	Revision string   `json:"config_revision"`
	Models   []string `json:"models"`
	Prefix   string   `json:"prefix"`
	Bind     bool     `json:"bind_provider"`
}

func (s *Server) importWorkerModels(w http.ResponseWriter, r *http.Request) {
	s.run(w, 200, func() (*canonical.Value, error) {
		spec, err := s.runningWorker(r)
		if err != nil {
			return nil, err
		}
		var in workerImport
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || in.Revision == "" || len(in.Models) == 0 || len(in.Models) > 100 || len(in.Prefix) > 64 || strings.ContainsAny(in.Prefix, "\x00\r\n") {
			return nil, httpErrorf(422, "请选择 1–100 个模型并提交有效配置版本")
		}
		available, err := s.discoverWorkerModels(r, spec)
		if err != nil {
			return nil, err
		}
		for _, id := range in.Models {
			index := sort.SearchStrings(available, id)
			if index == len(available) || available[index] != id {
				return nil, httpErrorf(409, "模型目录已变更，请刷新")
			}
		}
		_, err = s.updateConfig(r, func(data *canonical.Value) error { return bindWorkerModels(data, spec, in) }, &in.Revision)
		if err != nil {
			return nil, err
		}
		return canonicalFromAny(map[string]int{"imported": len(in.Models)})
	})
}

func bindWorkerModels(data *canonical.Value, spec cpaworker.Spec, in workerImport) error {
	provider, key := workerBinding(data, spec)
	if provider == "" {
		if !in.Bind {
			return httpErrorf(409, "尚未绑定供应商，请确认创建同名供应商")
		}
		provider, key = spec.ID, "worker"
		if _, err := configops.CreateProvider(data, provider, workerBase(spec), configops.CreateProviderOptions{}); err != nil {
			return err
		}
		if _, err := configops.CreateProviderKey(data, provider, key, spec.APIKey, configops.CreateProviderKeyOptions{Enabled: configops.BoolPtr(false)}); err != nil {
			return err
		}
	}
	for _, model := range in.Models {
		target := objectOf(canonical.ObjectPair{Key: "provider", Value: canonical.NewString(provider)}, canonical.ObjectPair{Key: "key", Value: canonical.NewString(key)}, canonical.ObjectPair{Key: "upstream_model", Value: canonical.NewString(model)})
		if _, err := configops.CreateModel(data, strings.TrimSpace(in.Prefix)+model, configops.CreateModelOptions{Targets: []*canonical.Value{target}}); err != nil {
			return err
		}
	}
	return nil
}
