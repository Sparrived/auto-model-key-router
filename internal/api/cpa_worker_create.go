package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/configops"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
)

type createWorkerRequest struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	AutoStart    bool   `json:"auto_start"`
	BindProvider bool   `json:"bind_provider"`
	Revision     string `json:"config_revision"`
}

func newWorkerKey() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// 系统只能识别正在监听的端口；还要避开当前处于停止状态的实例和已有本机供应商。
func availableWorkerPort(data *canonical.Value) (int, error) {
	used := map[string]bool{}
	for _, name := range []string{"cpa_instances", "providers"} {
		rows := data.Lookup(name)
		if !rows.IsObject() {
			continue
		}
		for _, id := range rows.Obj.Keys() {
			addr, err := url.Parse(rows.Lookup(id).Lookup("base_url").StringValue())
			if err == nil && (net.ParseIP(addr.Hostname()).IsLoopback() || strings.EqualFold(addr.Hostname(), "localhost")) {
				used[addr.Port()] = true
			}
		}
	}
	for range 16 {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			break
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if port >= 1024 && !used[strconv.Itoa(port)] {
			return port, nil
		}
	}
	return 0, httpErrorf(409, "没有可分配的本机回环端口")
}

// 只接受业务选项，端口、密钥、目录和可执行文件不由客户端指定。创建与启动分开，
// 使缺少二进制、端口后续被占用等情况不会留下半次配置更新。
func (s *Server) handleCreateWorker(w http.ResponseWriter, r *http.Request) {
	s.run(w, http.StatusOK, func() (*canonical.Value, error) {
		if !localWorkerRequest(r) || !s.OpsEnabled || s.Workers == nil {
			return nil, httpErrorf(403, "仅允许本机直连创建托管实例")
		}
		var in createWorkerRequest
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || in.Revision == "" {
			return nil, httpErrorf(422, "创建参数无效或缺少配置版本")
		}
		if !cpaworker.ValidID(in.ID) {
			return nil, httpErrorf(422, "实例 ID 只能包含 1–64 位小写字母、数字和连字符，不能使用设备保留名")
		}
		label := strings.TrimSpace(in.Label)
		if label == "" {
			label = in.ID
		}
		var spec cpaworker.Spec
		var base string
		_, err := s.updateConfigCore(r, &in.Revision, func() (string, error) {
			cfg, err := s.authorizedConfig(r)
			if err != nil {
				return "", err
			}
			if cfg.LocalAPIKey == "" {
				return "", httpErrorf(403, "请先设置本地主密钥")
			}
			return "", nil
		}, func(data *canonical.Value, _ string) error {
			instances, err := configops.CPAInstances(data)
			if err != nil {
				return err
			}
			if _, bound := s.workerSpecs.Load(in.ID); bound || instances.Obj.Has(in.ID) || !s.Workers.CanCreate(in.ID) {
				return httpErrorf(409, "实例 ID 或数据目录已存在或不可用，请更换 ID")
			}
			port, err := availableWorkerPort(data)
			if err != nil {
				return err
			}
			base = "http://127.0.0.1:" + strconv.Itoa(port)
			spec = cpaworker.Spec{ID: in.ID, Port: port, ManagementKey: newWorkerKey(), APIKey: newWorkerKey()}
			if in.BindProvider {
				if _, err := configops.CreateProvider(data, in.ID, base, configops.CreateProviderOptions{}); err != nil {
					return err
				}
				// 创建时端口尚未被 Worker 持有，不能让正常推理流量自动发往该端口。
				if _, err := configops.CreateProviderKey(data, in.ID, "worker", spec.APIKey, configops.CreateProviderKeyOptions{Enabled: configops.BoolPtr(false)}); err != nil {
					return err
				}
			}
			entry := canonical.NewObject()
			entry.SetKey("worker", canonical.NewBool(true))
			entry.SetKey("auto_start", canonical.NewBool(in.AutoStart))
			entry.SetKey("label", canonical.NewString(label))
			entry.SetKey("base_url", canonical.NewString(base))
			entry.SetKey("management_key", canonical.NewString(spec.ManagementKey))
			entry.SetKey("worker_api_key", canonical.NewString(spec.APIKey))
			instances.SetKey(in.ID, entry)
			data.SetKey("cpa_instances", instances)
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.workerSpecs.Store(in.ID, spec)
		return canonicalFromAny(map[string]any{"id": in.ID, "base_url": base, "worker": s.Workers.Status(in.ID)})
	})
}
