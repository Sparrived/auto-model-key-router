package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/composeupdate"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
	"github.com/Sparrived/auto-model-key-router/internal/nativeupdate"
	"github.com/Sparrived/auto-model-key-router/internal/selfupdate"
	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

func (a *App) hostHooks() autoupdate.Hooks {
	return autoupdate.Hooks{Current: a.hostIdentity, Capability: a.hostCapability, Check: func(ctx context.Context, _ artifact) (artifact, string, error) { return a.checkHost(ctx, nil) }, Install: a.installHost, Authorized: func() bool { return a.webuiEnabled && a.authorizedUpdates() }}
}
func (a *App) hostIdentity() artifact {
	source := "native"
	if a.options.Container {
		source = "compose"
	}
	return artifact{Source: source, AssetVersion: a.options.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}
}
func (a *App) hostCapability() (bool, string, bool) {
	if a.options.Container {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		state, e := (composeupdate.Client{}).Status(ctx)
		if e != nil {
			return false, "仅可检查，需安装宿主助手", false
		}
		if !state.Available {
			return false, "宿主策略未授权安装或需人工修复", false
		}
		return true, "", false
	}
	if a.options.SelfUpdate == nil {
		return false, "当前构建未接入主程序更新", false
	}
	ok, reason := nativeupdate.Available(a.configPath)
	return ok, reason, false
}

// 只读 latest 的正式 vX.Y.Z；不信任载荷中的 browser_download_url。
func (a *App) checkHost(ctx context.Context, tr http.RoundTripper) (artifact, string, error) {
	var release *canonical.Value
	result := updatecheck.CheckLatestRelease(func(url string, _ map[string]string, timeout time.Duration) (*canonical.Value, error) {
		body, e := cpaworker.FetchComponent(ctx, tr, url, timeout)
		if e != nil {
			return nil, e
		}
		defer body.Close()
		const limit = 2 << 20
		raw, e := io.ReadAll(io.LimitReader(body, limit+1))
		if e != nil || len(raw) > limit {
			return nil, autoupdate.ErrInvalid
		}
		release, e = canonical.Parse(raw)
		return release, e
	}, a.options.Version, 15*time.Second)
	if result.Error != nil || result.LatestVersion == nil {
		return artifact{}, "", autoupdate.ErrInvalid
	}
	v := *result.LatestVersion
	if _, e := time.Parse(time.RFC3339, release.Lookup("published_at").StringValue()); e != nil {
		return artifact{}, "", autoupdate.ErrInvalid
	}
	if !autoupdate.Patch(a.options.Version, v) {
		return artifact{}, v, nil
	}
	c := a.hostIdentity()
	c.Tag = "v" + v
	c.AssetVersion = v
	c.Asset = selfupdate.AssetName(v, c.OS, c.Arch)
	seen := map[string]string{}
	for _, row := range release.Lookup("assets").Items() {
		name := row.Lookup("name").StringValue()
		if name != c.Asset && name != "checksums.txt" {
			continue
		}
		size, _ := row.Lookup("size").AsInt()
		digest, ok := strings.CutPrefix(row.Lookup("digest").StringValue(), "sha256:")
		b, e := hex.DecodeString(digest)
		if !ok || e != nil || len(b) != 32 || hex.EncodeToString(b) != digest || seen[name] != "" || size < 1 || size > 256<<20 || row.Lookup("state").StringValue() != "uploaded" {
			return artifact{}, v, autoupdate.ErrInvalid
		}
		seen[name] = digest
	}
	if len(seen) != 2 {
		return artifact{}, v, autoupdate.PublicError("正式发行缺少本平台资产或校验清单")
	}
	c.Digest = seen[c.Asset]
	return c, v, nil
}

func (a *App) installHost(ctx context.Context, _ string, c artifact) outcome {
	if !autoupdate.Patch(a.options.Version, c.AssetVersion) {
		return outcome{Phase: "deferred", Reason: "仅允许同系列正式补丁"}
	}
	buf := make([]byte, 16)
	rand.Read(buf)
	id := hex.EncodeToString(buf)
	intent := composeupdate.Intent{ID: id, Version: c.AssetVersion, Scope: "patch"}
	client := composeupdate.Client{}
	var resume func()
	drain := func(ctx context.Context) (func(), error) {
		undo, e := a.drain(ctx, true)
		if e != nil {
			return nil, e
		}
		ids, ok := a.workerSet()
		if !ok || len(ids) > 0 && (!a.workerPersistent || !a.updates.Policy("worker").Exclusive) {
			undo()
			return nil, autoupdate.ErrBusy
		}
		j := restartIntent{ID: id, Workers: ids, Version: c.AssetVersion, Previous: a.options.Version, At: time.Now().UTC()}
		if autoupdate.Write(a.intentPath(), j) != nil {
			undo()
			return nil, autoupdate.ErrStorage
		}
		resume = func() { _ = os.Remove(a.intentPath()); undo() }
		return resume, nil
	}
	if !a.options.Container {
		result := nativeupdate.Install(ctx, a.configPath, c, drain)
		if result.Phase == "restarting" && resume != nil {
			a.updateWatch.Add(1)
			go a.awaitStop(a.updateCtx, id, c.AssetVersion, resume)
		}
		return result
	}
	failed := outcome{Phase: "deferred", Reason: "宿主未授权、镜像尚未就绪或部署不受支持"}
	wait, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	st, e := client.Prepare(wait, intent)
	if e != nil {
		return failed
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = client.Cancel(context.Background(), intent)
		}
	}()
	for st.Phase == "preparing" {
		select {
		case <-wait.Done():
			return failed
		case <-time.After(time.Second):
		}
		st, e = client.Status(wait)
		if e != nil || st.Intent != intent {
			return failed
		}
	}
	if st.Phase != "prepared" {
		return failed
	}
	undo, e := drain(ctx)
	if e != nil {
		return outcome{Phase: "deferred", Reason: "在途请求、实例状态或独占声明未满足"}
	}
	st, e = client.Commit(ctx, intent)
	if e != nil || st.Phase != "accepted" {
		// 回执可能丢失：只有明确拒绝才能立刻重新放行流量。
		if errors.Is(e, composeupdate.ErrRejected) {
			undo()
			return failed
		}
	}
	committed = true
	a.updateWatch.Add(1)
	go a.awaitStop(a.updateCtx, id, c.AssetVersion, undo)
	return outcome{Phase: "restarting", Reason: "等待宿主校验实际镜像、主程序和原 Worker 集合"}
}

func (a *App) hostResult(ctx context.Context, id, version string) string {
	if a.options.Container {
		s, e := (composeupdate.Client{}).Status(ctx)
		if e == nil && s.ID == id && s.Version == version {
			return s.Phase
		}
		return ""
	}
	v, phase := nativeupdate.Result(a.configPath)
	if v != version {
		return ""
	}
	return phase
}

// 在旧进程中保留门禁直至宿主确实停服，助手拒绝或未接管时恢复可用性。
func (a *App) awaitStop(ctx context.Context, id, version string, resume func()) {
	defer a.updateWatch.Done()
	wait, stop := context.WithTimeout(ctx, 3*time.Minute)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
		if wait.Err() == nil && a.updates.Phase("main") != "restarting" {
			continue
		}
		phase := a.hostResult(wait, id, version)
		if phase == "blocked" || phase == "cancelled" || phase == "failed" || phase == "rolled_back" || wait.Err() != nil {
			if ctx.Err() == nil {
				resume()
				a.updates.Recovered("main", outcome{Phase: "failed", Reason: "助手未接管或拒绝切换，已撤销排空", Isolate: true})
			}
			return
		}
	}
}
func (a *App) resumeHostWorkers(ctx context.Context) bool {
	var j restartIntent
	if a.configPath == "" || autoupdate.Read(a.intentPath(), &j) != nil {
		return false
	}
	if !autoupdate.Patch(j.Previous, j.Version) || a.options.Version != j.Version && a.options.Version != j.Previous {
		return false
	}
	specs, ok := a.api.WorkerSpecs()
	if !ok {
		return true
	}
	for _, spec := range specs {
		if slices.Contains(j.Workers, fmt.Sprintf("%x", sha256.Sum256([]byte(spec.ID)))) {
			if err := a.api.Workers.Start(ctx, spec); err != nil {
				return true
			}
		}
	}
	return true
}

func (a *App) reconcileHost(ctx context.Context) bool {
	var j restartIntent
	if a.configPath == "" {
		return true
	}
	err := autoupdate.Read(a.intentPath(), &j)
	if os.IsNotExist(err) {
		if p := a.updates.Phase("main"); p == "installing" || p == "restarting" {
			a.updates.Recovered("main", outcome{Phase: "failed", Reason: "重启意图不完整，请人工检查", Isolate: true})
		}
		return true
	}
	if err != nil {
		a.updates.Recovered("main", outcome{Phase: "rollback_failed", Reason: "无法读取主程序恢复记录，请人工核实"})
		return false
	}
	if !a.options.Container {
		nativeupdate.Recover(ctx, a.configPath)
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		phase := a.hostResult(wait, j.ID, j.Version)
		switch phase {
		case "rolled_back", "succeeded", "failed", "rollback_failed", "cancelled", "blocked":
			ids, ok := a.workerSet()
			if !ok || !slices.Equal(ids, j.Workers) || phase == "succeeded" && a.options.Version != j.Version || phase == "rolled_back" && a.options.Version != j.Previous {
				phase = "rollback_failed"
			}
			result := outcome{Phase: phase, Reason: "更新失败，请查看宿主助手的本地日志", Isolate: phase != "succeeded"}
			if phase == "succeeded" {
				result.Reason = "已核验重启版本、就绪状态和原 Worker 集合"
			} else if phase == "rolled_back" {
				result.Reason = "已恢复旧版本及原 Worker 集合"
			}
			a.updates.Recovered("main", result)
			if phase == "rollback_failed" {
				return false
			}
			_ = os.Remove(a.intentPath())
			return true
		}
		select {
		case <-wait.Done():
			if ctx.Err() == nil {
				a.updates.Recovered("main", outcome{Phase: "rollback_failed", Reason: "助手未确认恢复结果，请人工核验", Isolate: true})
			}
			return false
		case <-time.After(time.Second):
		}
	}
}
