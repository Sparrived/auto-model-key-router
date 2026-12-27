package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/proxy"
	"github.com/Sparrived/auto-model-key-router/internal/runtime"
)

type gatedTransport func(*http.Request) (*http.Response, error)

func (f gatedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type leasedBody struct {
	io.ReadCloser
	release func()
}

func (b *leasedBody) Close() error { defer b.release(); return b.ReadCloser.Close() }
func (a *App) isWorker(addr string) bool {
	if a.api == nil || !strings.HasPrefix(addr, "127.0.0.1:") {
		return false
	}
	_, ok := a.api.WorkerAt(addr)
	return ok
}
func (a *App) managedTransport(t http.RoundTripper, managed func(string) bool) http.RoundTripper {
	return gatedTransport(func(r *http.Request) (*http.Response, error) {
		if !managed(r.URL.Host) {
			return t.RoundTrip(r)
		}
		release, ok := a.workerGate.Enter()
		if !ok {
			return nil, autoupdate.ErrBusy
		}
		if r.Method == http.MethodPost {
			r = proxy.WithWorkerTierReport(r)
		}
		resp, e := t.RoundTrip(r)
		if e != nil || resp.Body == nil {
			release()
			return resp, e
		}
		resp.Body = &leasedBody{resp.Body, release}
		return resp, nil
	})
}

func (a *App) admission(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path != "/health/update-ready" && path != "/health" && path != "/ws/events" {
			if a.confirming.Load() && (!strings.HasPrefix(path, "/ui/") || r.Method != "GET") {
				writeErrorEnvelope(w, 503, "更新后正在等待独立助手验收，请稍后重试")
				return
			}
			release, ok := a.mainGate.Enter()
			if !ok {
				writeErrorEnvelope(w, 503, "主程序正在维护")
				return
			}
			defer release()
			if strings.HasPrefix(path, "/api/") && r.Method != http.MethodGet && r.Method != http.MethodHead {
				done, ok := a.mutationGate.Enter()
				if !ok {
					writeErrorEnvelope(w, 409, "托管实例正在维护")
					return
				}
				defer done()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// 主程序排空覆盖 /v1 WebSocket 的整个 handler；Worker 按真实上游逐笔排空，不阻断其他供应商。
func (a *App) drain(ctx context.Context, host bool) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	gates := []*autoupdate.Gate{&a.mutationGate, &a.workerGate}
	if host {
		gates = append([]*autoupdate.Gate{&a.mainGate}, gates...)
	}
	var releases []func()
	resume := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, g := range gates {
		done, err := g.Drain(ctx)
		if err != nil {
			resume()
			return nil, err
		}
		releases = append(releases, done)
	}
	if _, ok := a.api.WorkerSpecs(); !ok && a.api.Workers != nil || !a.authorizedUpdates() || ctx.Err() != nil || !autoupdate.WithinWindow(ctx) {
		resume()
		return nil, autoupdate.ErrBusy
	}
	return resume, nil
}

func (a *App) automationHandler(base string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.withFullAuth(w, r, func(res *runtime.RuntimeResources) {
			if res.Config.LocalAPIKey == "" {
				writeErrorEnvelope(w, 403, "更新需要管理员密钥")
				return
			}
			a.updates.Serve("main", base, w, r)
		})
	}
}

func (a *App) workerSet() ([]string, bool) {
	ids := []string{}
	if a.api.Workers == nil {
		return ids, false
	}
	specs, ok := a.api.WorkerSpecs()
	if !ok {
		return ids, false
	}
	for _, s := range specs {
		switch a.api.Workers.Status(s.ID).State {
		case "running":
			ids = append(ids, fmt.Sprintf("%x", sha256.Sum256([]byte(s.ID))))
		case "stopped":
		default:
			return nil, false
		}
	}
	sort.Strings(ids)
	return ids, true
}
func (a *App) updateHealth(w http.ResponseWriter, r *http.Request) {
	host, _, e := net.SplitHostPort(r.RemoteAddr)
	if e != nil || !net.ParseIP(host).IsLoopback() {
		writeNotFound(w)
		return
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-forwarded-") || strings.EqualFold(k, "Forwarded") || strings.EqualFold(k, "X-Real-IP") {
			writeNotFound(w)
			return
		}
	}
	ids, ok := a.workerSet()
	n, d := a.mainGate.State()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"version": a.options.Version, "active_requests": n, "draining": d, "workers": ids, "ready": ok && a.updateReady.Load()})
}

func mounted(root string) bool {
	b, e := os.ReadFile("/proc/self/mountinfo")
	if e != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 5 && f[4] != "/" && (root == f[4] || strings.HasPrefix(root, f[4]+"/")) && strings.HasPrefix(f[5], "rw,") && !strings.Contains(line, " - tmpfs ") {
			return true
		}
	}
	return false
}
func volumeWorker(seed, root string) (string, error) {
	dir := filepath.Join(root, ".component")
	if autoupdate.PrivateDir(root) != nil || autoupdate.PrivateDir(dir) != nil {
		return "", autoupdate.ErrStorage
	}
	target := filepath.Join(dir, filepath.Base(seed))
	if fi, e := os.Lstat(target); e == nil {
		if !fi.Mode().IsRegular() {
			return "", autoupdate.ErrStorage
		}
		return target, nil
	} else if !os.IsNotExist(e) {
		return "", e
	}
	// 已有安装痕迹时不能用镜像内的旧文件覆盖恢复现场。
	if files, e := os.ReadDir(dir); e != nil || len(files) > 0 {
		return target, e
	}
	info, e := os.Lstat(seed)
	if os.IsNotExist(e) {
		return target, nil
	}
	if e != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 256<<20 {
		return "", autoupdate.ErrStorage
	}
	f, e := os.Open(seed)
	if e != nil {
		return "", e
	}
	defer f.Close()
	tmp, e := os.CreateTemp(dir, ".seed-*")
	if e != nil {
		return "", e
	}
	defer os.Remove(tmp.Name())
	n, e := io.Copy(tmp, io.LimitReader(f, info.Size()+1))
	if e != nil || n != info.Size() || tmp.Chmod(0755) != nil || tmp.Sync() != nil {
		tmp.Close()
		return "", autoupdate.ErrStorage
	}
	if tmp.Close() != nil || os.Link(tmp.Name(), target) != nil {
		return "", autoupdate.ErrStorage
	}
	return target, nil
}
