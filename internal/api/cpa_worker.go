package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/configops"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
)

func publicCPAInstances(data *canonical.Value) (*canonical.Value, error) {
	instances, err := configops.CPAInstances(data)
	if err != nil {
		return nil, err
	}
	out := instances.Clone()
	for _, id := range out.Obj.Keys() {
		row := out.Lookup(id)
		if managed, _ := row.Lookup("worker").AsBool(); managed {
			row.DeleteKey("management_key")
			row.DeleteKey("worker_api_key")
		}
	}
	return out, nil
}

func workerSpec(inst configops.CPAInstance) (cpaworker.Spec, bool) {
	const prefix = "http://127.0.0.1:"
	port, err := strconv.Atoi(strings.TrimPrefix(inst.BaseURL, prefix))
	if !inst.Worker || !cpaworker.ValidID(inst.ID) || err != nil || port < 1024 || port > 65535 || inst.BaseURL != prefix+strconv.Itoa(port) || inst.ManagementKey == inst.WorkerKey {
		return cpaworker.Spec{}, false
	}
	for _, key := range []string{inst.ManagementKey, inst.WorkerKey} {
		if len(key) < 32 || len(key) > 64 || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
			return cpaworker.Spec{}, false
		}
	}
	return cpaworker.Spec{ID: inst.ID, Port: port, ManagementKey: inst.ManagementKey, APIKey: inst.WorkerKey}, true
}

// 启动时绑定本机许可的实例；之后仅专用创建接口能新增，导入配置和热重载不能扩大控制范围。
func (s *Server) BindCPAWorkers(manager *cpaworker.Manager) {
	if manager == nil {
		return
	}
	data, err := s.managementConfigData()
	if err != nil {
		return
	}
	instances, err := configops.ParseCPAInstances(data)
	if err != nil {
		return
	}
	s.Workers = manager
	manager.SetUsageHandler(s.HandleWorkerUsage)
	for _, inst := range instances {
		if spec, ok := workerSpec(inst); ok {
			s.workerSpecs.Store(inst.ID, spec)
			if inst.AutoStart {
				s.workerAuto = append(s.workerAuto, spec)
			}
		}
	}
}

// WorkerSpecs 返回当前绑定和持久配置的交集；不允许更新过程采纳热重载注入的其他实例。
func (s *Server) WorkerSpecs() ([]cpaworker.Spec, bool) {
	data, e := s.managementConfigData()
	if e != nil {
		return nil, false
	}
	instances, e := configops.ParseCPAInstances(data)
	if e != nil {
		return nil, false
	}
	var specs []cpaworker.Spec
	for _, inst := range instances {
		if !inst.Worker {
			continue
		}
		v, ok := workerSpec(inst)
		bound, found := s.boundWorker(inst.ID)
		if !ok || !found || v != bound {
			return nil, false
		}
		specs = append(specs, v)
	}
	n := 0
	s.workerSpecs.Range(func(_, _ any) bool { n++; return true })
	return specs, n == len(specs)
}

func (s *Server) StartCPAWorkers(ctx context.Context) {
	for _, spec := range s.workerAuto {
		if ctx.Err() != nil {
			return
		}
		if err := s.Workers.Start(ctx, spec); err != nil && ctx.Err() == nil {
			s.logger().Warn("托管 CPA Worker 启动失败", "instance", spec.ID, "error", err)
		}
	}
}

func (s *Server) workerStatus(inst configops.CPAInstance) cpaworker.Status {
	if s.Workers == nil {
		return cpaworker.Status{State: "disabled"}
	}
	bound, _ := s.workerSpecs.Load(inst.ID)
	if spec, ok := workerSpec(inst); !ok || spec != bound {
		return cpaworker.Status{State: "disabled", Error: "检查托管实例的本机配置并重启 AMKR"}
	}
	return s.Workers.Status(inst.ID)
}

// 停止时端口可能已被其他程序占用，所有管理路径都不能再向该端口发送管理密钥。
func (s *Server) cpaInstances(data *canonical.Value) ([]configops.CPAInstance, error) {
	instances, err := configops.ParseCPAInstances(data)
	for i, inst := range instances {
		if inst.Worker && s.workerStatus(inst).State != "running" {
			instances[i].ManagementKey = ""
		}
	}
	return instances, err
}

// 空主密钥时通用管理接口允许匿名访问，不能据此授予进程及凭据控制权。
func (s *Server) requireWorkerOps(r *http.Request) error {
	cfg, err := s.authorizedConfig(r)
	if err != nil {
		return err
	}
	if cfg.LocalAPIKey == "" {
		return httpErrorf(403, "托管操作需要设置主密钥")
	}
	if s.Workers == nil {
		return httpErrorf(503, "当前服务未提供托管组件管理")
	}
	return nil
}

func (s *Server) boundWorker(id string) (cpaworker.Spec, bool) {
	v, _ := s.workerSpecs.Load(id)
	spec, ok := v.(cpaworker.Spec)
	return spec, ok
}

// WorkerAt 只用于回环地址的拨号检查。重复分配的端口不应向错误实例发送推理请求。
func (s *Server) WorkerAt(address string) (string, bool) {
	var id string
	found := false
	s.workerSpecs.Range(func(_, value any) bool {
		spec := value.(cpaworker.Spec)
		if address == "127.0.0.1:"+strconv.Itoa(spec.Port) {
			if found {
				id = ""
				return false
			}
			id, found = spec.ID, true
		}
		return true
	})
	return id, found
}

func (s *Server) runningWorker(r *http.Request) (cpaworker.Spec, error) {
	if err := s.requireWorkerOps(r); err != nil {
		return cpaworker.Spec{}, err
	}
	id := r.PathValue("instance_id")
	data, err := s.managementConfigData()
	if err != nil {
		return cpaworker.Spec{}, err
	}
	instances, err := configops.ParseCPAInstances(data)
	if err != nil {
		return cpaworker.Spec{}, err
	}
	for _, inst := range instances {
		if inst.ID == id && s.workerStatus(inst).State == "running" && s.Workers.Probe(r.Context(), id) {
			spec, _ := s.boundWorker(id)
			return spec, nil
		}
	}
	return cpaworker.Spec{}, httpErrorf(409, "本机托管实例未运行或配置已变更")
}

func (s *Server) handleWorkerAction(w http.ResponseWriter, r *http.Request) {
	s.run(w, http.StatusOK, func() (*canonical.Value, error) {
		if err := s.requireWorkerOps(r); err != nil {
			return nil, err
		}
		id, action := r.PathValue("instance_id"), r.PathValue("action")
		spec, ok := s.boundWorker(id)
		if !ok || s.Workers == nil {
			return nil, httpErrorf(409, "实例未绑定本机 Worker，请检查配置并重启 AMKR")
		}
		if action != "start" && action != "stop" && action != "restart" {
			return nil, httpErrorf(404, "未知 Worker 操作")
		}
		if action != "stop" {
			data, err := s.managementConfigData()
			if err != nil {
				return nil, err
			}
			instances, err := configops.ParseCPAInstances(data)
			if err != nil {
				return nil, err
			}
			bound := false
			for _, inst := range instances {
				if current, valid := workerSpec(inst); valid && current == spec {
					bound = true
					break
				}
			}
			if !bound {
				return nil, httpErrorf(409, "托管配置已变更，请重启 AMKR")
			}
		}
		if action != "start" {
			if err := s.Workers.Stop(r.Context(), id); err != nil {
				return nil, httpErrorf(409, "Worker 停止失败: %s", err)
			}
		}
		if action != "stop" {
			if err := s.Workers.Start(r.Context(), spec); err != nil {
				return nil, httpErrorf(409, "Worker 启动失败: %s", err)
			}
		}
		if s.QuotaGuard != nil {
			s.QuotaGuard.Trigger()
		}
		return canonicalFromAny(s.Workers.Status(id))
	})
}
