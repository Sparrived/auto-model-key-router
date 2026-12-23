package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
)

type artifact = autoupdate.Candidate
type outcome = autoupdate.Outcome

func (a *App) authorizedUpdates() bool {
	current := a.manager.Current()
	return current != nil && current.Config.LocalAPIKey != "" && a.updateReady.Load()
}

func (a *App) initAutomation() {
	c := autoupdate.New(autoupdate.Directory(a.configPath), a.options.Version, a.options.Logger)
	c.Notify = func(name, phase string) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		a.eventBus.Broadcast(ctx, "update_result", canonical.NewObjectOf(canonical.ObjectPair{Key: "channel", Value: canonical.NewString(name)}, canonical.ObjectPair{Key: "phase", Value: canonical.NewString(phase)}))
	}
	a.updates = c
	a.api.Updates = c
	a.api.WorkerInstallDisabled = a.options.Container && !a.workerPersistent
	if a.configPath != "" {
		if _, err := os.Lstat(a.intentPath()); !os.IsNotExist(err) {
			a.confirming.Store(true)
		}
	}
	c.Register("main", a.hostHooks())
	h := autoupdate.Hooks{Authorized: a.authorizedUpdates, Current: a.currentWorker, Capability: a.workerCapability, Check: a.checkWorker, Install: a.installWorker}
	if m := a.api.Workers; m != nil {
		h.Clear = m.ClearQuarantine
		h.Quarantine = m.QuarantinedVersion
	}
	c.Register("worker", h)
}
func workerArtifact(v cpaworker.Candidate) artifact {
	return artifact{Source: v.Source, Tag: v.Tag, Asset: v.Asset, AssetVersion: v.AssetVersion, SDKVersion: v.SDKVersion, OS: v.OS, Arch: v.Arch, Protocol: v.Protocol, Digest: v.Digest}
}
func workerCandidate(v artifact) cpaworker.Candidate {
	return cpaworker.Candidate{Source: v.Source, Tag: v.Tag, Asset: v.Asset, Version: v.AssetVersion, AssetVersion: v.AssetVersion, SDKVersion: v.SDKVersion, OS: v.OS, Arch: v.Arch, Protocol: v.Protocol, Digest: v.Digest}
}
func (a *App) currentWorker() artifact {
	if a.api.Workers == nil {
		return artifact{Source: "unknown", Protocol: 1}
	}
	v, err := a.api.Workers.CurrentCandidate()
	if err != nil {
		return artifact{Source: "unknown", Protocol: 1, OS: runtime.GOOS, Arch: runtime.GOARCH}
	}
	if v.Source == "" {
		v.Source = "local"
		v.OS = runtime.GOOS
		v.Arch = runtime.GOARCH
		v.Protocol = 1
	}
	return workerArtifact(v)
}
func (a *App) workerCapability() (bool, string, bool) {
	m := a.api.Workers
	if m == nil {
		return false, "托管组件不可用", false
	}
	state, err := m.Component(context.Background(), "read")
	if err != nil {
		return false, "组件忙或本地记录不可验证", false
	}
	if !a.workerPersistent {
		return false, "需要挂载持久化配置和 Worker 数据卷", false
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return false, "本平台暂无独立 Worker，请使用随附包", state.CanRollback
	}
	return true, "", state.CanRollback
}
func (a *App) checkWorker(ctx context.Context, local artifact) (artifact, string, error) {
	if local.Source == "unknown" {
		return artifact{}, "", autoupdate.PublicError("本地组件记录冲突或忙碌，未检查")
	}
	v := workerCandidate(local)
	if v.Source == "local" {
		v.Source = ""
	}
	newest, e := cpaworker.Discover(ctx, nil, v, "latest")
	if errors.Is(e, cpaworker.ErrNoCandidate) {
		return artifact{}, "", nil
	}
	if e != nil {
		return artifact{}, "", discoveryError(e)
	}
	policy := "patch"
	if local.Digest == "" {
		policy = "manual"
	}
	target, e := cpaworker.Discover(ctx, nil, v, policy)
	if errors.Is(e, cpaworker.ErrNoCandidate) {
		target, e = cpaworker.Discover(ctx, nil, v, "major")
	}
	if errors.Is(e, cpaworker.ErrNoCandidate) {
		return artifact{}, newest.SDKVersion, nil
	}
	if e != nil {
		return artifact{}, newest.SDKVersion, discoveryError(e)
	}
	return workerArtifact(target), newest.SDKVersion, nil
}
func discoveryError(err error) error {
	for _, safe := range []error{cpaworker.ErrNoPlatform, cpaworker.ErrUnknownSDK, cpaworker.ErrReleaseConflict, cpaworker.ErrIncompleteScan, cpaworker.ErrRateLimited} {
		if errors.Is(err, safe) {
			return autoupdate.PublicError(safe.Error())
		}
	}
	return err
}
func (a *App) installWorker(ctx context.Context, action string, v artifact) outcome {
	if !a.updates.Policy("worker").Exclusive {
		return outcome{Phase: "deferred", Reason: "请先确认数据持久化且所有请求都经本机 AMKR"}
	}
	err := a.api.Workers.PerformUpdate(ctx, action, workerCandidate(v), func(ctx context.Context) (func(), error) { return a.drain(ctx, false) })
	switch {
	case err == nil:
		return outcome{Phase: "succeeded", Reason: "Worker 已完成身份、就绪及稳定期验证"}
	case errors.Is(err, cpaworker.ErrUpdateRolledBack):
		return outcome{Phase: "rolled_back", Reason: cpaworker.ErrUpdateRolledBack.Error(), Isolate: true}
	case errors.Is(err, cpaworker.ErrQuarantined):
		return outcome{Phase: "deferred", Reason: cpaworker.ErrQuarantined.Error()}
	case errors.Is(err, cpaworker.ErrRecoveryRequired):
		return outcome{Phase: "rollback_failed", Reason: cpaworker.ErrRecoveryRequired.Error(), Isolate: true}
	case errors.Is(err, cpaworker.ErrUpdateDeferred), errors.Is(err, cpaworker.ErrComponentBusy), errors.Is(err, autoupdate.ErrBusy), errors.Is(err, context.DeadlineExceeded):
		return outcome{Phase: "deferred", Reason: "等待在途请求结束或检查实例、配置及磁盘状态"}
	case errors.Is(err, cpaworker.ErrReleaseConflict):
		return outcome{Phase: "failed", Reason: "版本或二进制摘要冲突，已拒绝切换", Isolate: true}
	default:
		return outcome{Phase: "failed", Reason: "Worker 下载或维护预检失败，请检查磁盘、权限、网络及校验信息"}
	}
}

func (a *App) bootUpdates(ctx context.Context) {
	m := a.api.Workers
	handled := false
	if m != nil {
		// 没有日志不写盘、不抢占手动操作。仅有待恢复事务时才加持久目录锁。
		if _, err := os.Lstat(a.workerBinary + ".transaction.json"); !os.IsNotExist(err) {
			specs, valid := a.api.WorkerSpecs()
			release, e := a.updates.Lease()
			if e != nil || !valid {
				if a.options.Logger != nil {
					a.options.Logger.Error("托管更新恢复被阻止：配置不可确认或另一个进程正在维护，请检查后重启")
				}
				if release != nil {
					a.updates.Recovered("worker", outcome{Phase: "rollback_failed", Reason: cpaworker.ErrRecoveryRequired.Error(), Isolate: true})
					release()
				}
				return
			}
			handled, e = m.RecoverUpdate(ctx, specs)
			if e != nil {
				a.updates.Recovered("worker", outcome{Phase: "rollback_failed", Reason: cpaworker.ErrRecoveryRequired.Error(), Isolate: true})
				release()
				return
			}
			if handled {
				phase := "succeeded"
				if m.QuarantinedVersion() != "" {
					phase = "rolled_back"
				}
				a.updates.Recovered("worker", outcome{Phase: phase, Reason: "已恢复上次中断的 Worker 事务"})
			}
			release()
		}
		if !handled && !a.resumeHostWorkers(ctx) {
			a.api.StartCPAWorkers(ctx)
		}
	}
	if ctx.Err() != nil {
		return
	}
	a.updateReady.Store(true)
	if !a.reconcileHost(ctx) {
		return
	}
	a.confirming.Store(false)
	if phase := a.updates.Phase("worker"); phase == "installing" || phase == "pending" {
		a.updates.Recovered("worker", outcome{Phase: "deferred", Reason: "上次执行中断，需重新检查"})
	}
	a.updates.Start()
}

func (a *App) intentPath() string {
	return filepath.Join(autoupdate.Directory(a.configPath), "restart.json")
}

type restartIntent struct {
	Version, Previous, ID string
	Workers               []string
	At                    time.Time
}
