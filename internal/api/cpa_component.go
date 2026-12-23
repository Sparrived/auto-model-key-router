package api

import (
	"errors"
	"net/http"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
)

// 操作由固定路由决定，不接受版本、URL、文件路径或命令参数。
func (s *Server) registerWorkerComponents(mux *http.ServeMux) []string {
	var patterns []string
	for _, action := range []string{"read", "check", "install", "rollback"} {
		pattern := "POST /api/cpa-worker-component/" + action
		if action == "read" {
			pattern = "GET /api/cpa-worker-component"
		}
		patterns = append(patterns, pattern)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			s.run(w, http.StatusOK, func() (*canonical.Value, error) {
				if err := s.requireWorkerOps(r); err != nil {
					return nil, err
				}
				if r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 {
					return nil, httpErrorf(422, "组件接口不接受参数")
				}
				if action != "read" && s.Updates != nil {
					if action != "check" && s.WorkerInstallDisabled {
						return nil, httpErrorf(409, "请先挂载可写、可执行的持久数据卷")
					}
					if action == "install" && s.Updates.Policy("worker").Locked {
						return nil, httpErrorf(409, "Worker 版本已锁定")
					}
					unlock, e := s.Updates.Lease()
					if e != nil {
						return nil, httpErrorf(409, "更新任务冲突或状态目录不可写")
					}
					defer unlock()
				}
				status, err := s.Workers.Component(r.Context(), action)
				if errors.Is(err, cpaworker.ErrComponentBusy) {
					return nil, httpErrorf(409, "%s", err)
				}
				if err != nil {
					return nil, httpErrorf(502, "%s", err)
				}
				return canonicalFromAny(status)
			})
		})
	}
	return patterns
}
