package nativeupdate

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
	"github.com/Sparrived/auto-model-key-router/internal/selfupdate"
	"github.com/Sparrived/auto-model-key-router/internal/service"
	"github.com/Sparrived/auto-model-key-router/internal/servicestatus"
	"golang.org/x/sys/unix"
)

const maxBinary = 256 << 20
const unit = service.SystemdUserServiceName

var suffix = regexp.MustCompile(`^\.amkr-native-[0-9]{1,16}$`)

func systemctl(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

func regular(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0022 == 0 && fi.Mode().Perm()&0100 != 0 && fi.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid()) && fi.Size() > 0 && fi.Size() <= maxBinary
}

func identity(target, cfg string, pid int) bool {
	if pid <= 1 || !regular(target) {
		return false
	}
	dir, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	fragment := filepath.Join(dir, ".config/systemd/user", unit)
	props, err := systemctl(3*time.Second, "show", unit, "--property=ActiveState,MainPID,FragmentPath,DropInPaths,NeedDaemonReload", "--no-pager")
	values := servicestatus.ParseSystemctlProperties(props)
	if err != nil || values["MainPID"] != strconv.Itoa(pid) || values["ActiveState"] != "active" || values["FragmentPath"] != fragment || values["DropInPaths"] != "" || values["NeedDaemonReload"] != "no" {
		return false
	}
	body, err := os.ReadFile(fragment)
	if err != nil {
		return false
	}
	cwd := servicestatus.ParseSystemdUnitFile(string(body))["WorkingDirectory"]
	args := []string{target, "--config", cfg, "--serve-foreground"}
	if !filepath.IsAbs(cwd) || string(body) != service.UnitText(cwd, args) {
		return false
	}
	proc := "/proc/" + strconv.Itoa(pid)
	cmd, err := os.ReadFile(proc + "/cmdline")
	if err != nil || string(cmd) != strings.Join(args, "\x00")+"\x00" {
		return false
	}
	return sameFile(proc+"/exe", target)
}

func sameFile(a, b string) bool {
	x, e := os.Stat(a)
	if e != nil {
		return false
	}
	y, e := os.Stat(b)
	return e == nil && os.SameFile(x, y)
}

func available(cfg, target string) (bool, string) {
	if Container() {
		return false, "容器内不允许替换主程序，请通过宿主更新镜像"
	}
	if !stable.MatchString(RunningVersion) {
		return false, "当前不是可升级的正式版本"
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return false, "当前架构无官方 Linux 二进制"
	}
	if !filepath.IsAbs(cfg) || !filepath.IsAbs(target) || strings.ContainsAny(cfg+target, "\n\r%$") {
		return false, "服务必须使用受支持的绝对配置和安装路径"
	}
	if _, e := exec.LookPath("systemd-run"); e != nil {
		return false, "缺少 systemd-run，无法建立独立恢复单元"
	}
	if !regular(target) {
		return false, "主程序必须是当前用户持有的普通可执行文件，且其他用户不可写"
	}
	if !identity(target, cfg, os.Getpid()) {
		return false, "仅支持由 AMKR 注册并正在运行的 Linux systemd 用户服务"
	}
	if !space(target) {
		return false, "安装目录不可写、不可执行或可用空间不足"
	}
	var t transaction
	if e := autoupdate.Read(statePath(cfg), &t); !os.IsNotExist(e) && (e != nil || t.Phase == "restarting" || t.Phase == "rollback_failed") {
		return false, "上一次主程序更新仍需确认，请检查事务记录和服务状态"
	}
	if address(cfg) == "" {
		return false, "服务没有可验证的本机回环地址"
	}
	return true, ""
}
func Available(cfg string) (bool, string) {
	target, _ := os.Executable()
	return available(cfg, target)
}

func space(target string) bool {
	dir := filepath.Dir(target)
	var fs unix.Statfs_t
	st, err := os.Stat(dir)
	return err == nil && st.IsDir() && st.Mode().Perm()&0022 == 0 && unix.Access(dir, unix.W_OK|unix.X_OK) == nil && unix.Statfs(dir, &fs) == nil && fs.Bsize > 0 && fs.Bavail >= (maxBinary+8<<20)/uint64(fs.Bsize) && fs.Flags&(unix.ST_NOEXEC|unix.ST_RDONLY) == 0
}

func checksum(path string) string {
	f, e := os.Open(path)
	if e != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(f, maxBinary+1))
	if e != nil || n == 0 || n > maxBinary {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hostArtifact(path string) bool {
	bi, e := buildinfo.ReadFile(path)
	if e != nil || bi.Path != "github.com/Sparrived/auto-model-key-router/cmd/amkr" {
		return false
	}
	var platform, arch string
	for _, s := range bi.Settings {
		switch s.Key {
		case "GOOS":
			platform = s.Value
		case "GOARCH":
			arch = s.Value
		}
	}
	return platform == runtime.GOOS && arch == runtime.GOARCH
}

func stage(ctx context.Context, tr http.RoundTripper, c autoupdate.Candidate, dst string) error {
	manifest, err := cpaworker.FetchComponent(ctx, tr, selfupdate.ChecksumsURL(c.AssetVersion), 15*time.Second)
	if err != nil {
		return errors.New("无法下载官方校验清单")
	}
	raw, err := io.ReadAll(io.LimitReader(manifest, (1<<20)+1))
	manifest.Close()
	if err != nil || len(raw) > 1<<20 || !manifestOK(string(raw), c) {
		return errors.New("校验清单异常或与发布摘要冲突")
	}
	resp, err := cpaworker.FetchComponent(ctx, tr, selfupdate.DownloadURL(c.AssetVersion, c.Asset), 3*time.Minute)
	if err != nil {
		return errors.New("无法下载官方主程序")
	}
	defer resp.Close()
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return autoupdate.ErrStorage
	}
	n, err := io.Copy(f, io.LimitReader(resp, maxBinary+1))
	syncErr := f.Sync()
	closeErr := f.Close()
	if err != nil || syncErr != nil || closeErr != nil || n == 0 || n > maxBinary || ctx.Err() != nil {
		return errors.New("主程序下载中断、超限或暂存失败")
	}
	if selfupdate.VerifySHA256(dst, c.Digest) != nil || !hostArtifact(dst) || os.Chmod(dst, 0755) != nil {
		return errors.New("主程序 SHA-256、平台、身份或执行权限校验失败")
	}
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(wait, dst, "--version")
	cmd.Args[0] = "amkr"
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "amkr "+c.AssetVersion {
		return errors.New("暂存文件无法运行或实际版本不符")
	}
	return nil
}

type readiness struct {
	Version  string
	Ready    bool
	Draining *bool
	Active   *int `json:"active_requests"`
	Workers  []string
}

func address(cfg string) string {
	b, e := os.ReadFile(cfg)
	if e != nil {
		return ""
	}
	raw, e := canonical.Parse(b)
	if e != nil {
		return ""
	}
	c, e := config.FromDict(raw)
	if e != nil {
		return ""
	}
	host := c.Host
	switch host {
	case "0.0.0.0", "localhost", "":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	if !net.ParseIP(host).IsLoopback() {
		return ""
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(c.Port)) + "/health/update-ready"
}
func probe(ctx context.Context, url, version string, drained bool) ([]string, bool) {
	client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e != nil {
		return nil, false
	}
	resp, e := client.Do(req)
	if e != nil {
		return nil, false
	}
	defer resp.Body.Close()
	data, e := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if e != nil || resp.StatusCode != 200 || len(data) >= 128<<10 {
		return nil, false
	}
	return decodeProbe(data, version, drained)
}
func decodeProbe(data []byte, version string, drained bool) ([]string, bool) {
	var s readiness
	if json.Unmarshal(data, &s) != nil || s.Version != version || !s.Ready || s.Draining == nil || *s.Draining != drained || s.Workers == nil || s.Active == nil || *s.Active < 0 || drained && *s.Active != 0 {
		return nil, false
	}
	return s.Workers, true
}

func Install(ctx context.Context, cfg string, c autoupdate.Candidate, drain drainFunc) autoupdate.Outcome {
	if !valid(c, RunningVersion) {
		return failed("候选不是本平台同系列的正式补丁")
	}
	target, _ := os.Executable()
	if ok, why := available(cfg, target); !ok {
		return failed(why)
	}
	url := address(cfg)
	if url == "" {
		return failed("服务没有可验证的本机回环地址")
	}
	dir, e := os.MkdirTemp(filepath.Dir(target), ".amkr-native-")
	if e != nil {
		return failed("无法建立同目录暂存区")
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()
	next, old := filepath.Join(dir, "next"), filepath.Join(dir, "previous")
	if os.Link(target, old) != nil || !sameFile(target, old) {
		return failed("无法建立旧程序回滚硬链接")
	}
	prev := checksum(old)
	if prev == "" {
		return failed("无法确认旧程序摘要")
	}
	if e = stage(ctx, nil, c, next); e != nil {
		return failed(e.Error())
	}
	if ctx.Err() != nil || !identity(target, cfg, os.Getpid()) || !sameFile(target, old) {
		return failed("当前服务或安装文件已变化")
	}
	undo, e := drain(ctx)
	if e != nil {
		return autoupdate.Outcome{Phase: "deferred", Reason: "服务未排空或运行条件改变"}
	}
	defer func() {
		if !keep {
			undo()
		}
	}()
	ids, ok := probe(ctx, url, RunningVersion, true)
	if !ok {
		return failed("无法核验原服务排空和 Worker 状态")
	}
	t := transaction{Candidate: c, From: RunningVersion, Previous: prev, Phase: "restarting", Nonce: filepath.Base(dir), PID: os.Getpid(), Workers: ids}
	if autoupdate.Write(statePath(cfg), t) != nil {
		return failed(autoupdate.ErrStorage.Error())
	}
	launch, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(launch, "systemd-run", "--user", "--collect", "--service-type=exec", "--unit="+helperName(t.Nonce), "--property=RuntimeMaxSec=220", "--", target, HelperFlag, cfg, t.Nonce)
	if cmd.Run() != nil {
		t.Phase = "failed"
		_ = autoupdate.Write(statePath(cfg), t)
		return failed("无法启动独立的 systemd 用户更新助手")
	}
	keep = true
	return autoupdate.Outcome{Phase: "restarting", Reason: "等待独立助手确认新版本、服务就绪和 Worker 集合"}
}

func lockHandoff(root string) (func(), error) {
	until := time.Now().Add(10 * time.Second)
	for {
		release, err := autoupdate.TryLock(root)
		if err != autoupdate.ErrBusy || time.Now().After(until) {
			return release, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func readyAfter(parent context.Context, target, cfg, url, version string, workers []string, oldPID int) bool {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	pid := 0
	var since time.Time
	for ctx.Err() == nil {
		out, _ := systemctl(2*time.Second, "show", unit, "--property=MainPID", "--value")
		next, _ := strconv.Atoi(out)
		ids, ok := probe(ctx, url, version, false)
		if next > 1 && next != oldPID && ok && slices.Equal(ids, workers) && sameFile("/proc/"+out+"/exe", target) {
			if next != pid {
				pid = next
				since = time.Now()
			} else if time.Since(since) >= 4*time.Second {
				return identity(target, cfg, next)
			}
		} else {
			pid = 0
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func helperName(nonce string) string {
	return "amkr-update-" + strings.TrimPrefix(nonce, ".amkr-native-") + ".service"
}

// 断电后临时单元不会随用户管理器恢复。只验证已运行的文件，绝不再次切换或自动重启。
func Recover(ctx context.Context, cfg string) {
	if !filepath.IsAbs(cfg) || Container() {
		return
	}
	var t transaction
	if autoupdate.Read(statePath(cfg), &t) != nil || t.Phase != "restarting" || !suffix.MatchString(t.Nonce) || !valid(t.Candidate, t.From) {
		return
	}
	unlock, e := autoupdate.TryLock(autoupdate.Directory(cfg))
	if e != nil {
		return
	}
	defer unlock()
	var now transaction
	if autoupdate.Read(statePath(cfg), &now) != nil || now.Nonce != t.Nonce || now.Phase != "restarting" {
		return
	}
	status, err := systemctl(3*time.Second, "show", helperName(t.Nonce), "--property=LoadState,ActiveState", "--no-pager")
	props := servicestatus.ParseSystemctlProperties(status)
	if err != nil && props["LoadState"] != "not-found" || props["ActiveState"] != "inactive" && props["ActiveState"] != "failed" {
		return
	}
	target, err := os.Executable()
	if err != nil || !identity(target, cfg, os.Getpid()) {
		return
	}
	actual := checksum(target)
	t.Phase = "rollback_failed"
	if readyAfter(ctx, target, cfg, address(cfg), RunningVersion, t.Workers, 0) {
		switch {
		case actual == t.Candidate.Digest && RunningVersion == t.Candidate.AssetVersion:
			t.Phase = "succeeded"
		case actual == t.Previous && RunningVersion == t.From:
			t.Phase = "rolled_back"
		}
	}
	if ctx.Err() == nil {
		_ = autoupdate.Write(statePath(cfg), t)
	}
}

func Helper(cfg, nonce string) int {
	if Container() || !filepath.IsAbs(cfg) || !suffix.MatchString(nonce) {
		return 1
	}
	target, e := os.Executable()
	if e != nil {
		return 1
	}
	root := autoupdate.Directory(cfg)
	unlock, e := lockHandoff(root)
	if e != nil {
		return 1
	}
	defer unlock()
	var t transaction
	if autoupdate.Read(statePath(cfg), &t) != nil || t.Phase != "restarting" || t.Nonce != nonce || t.From != RunningVersion || !valid(t.Candidate, t.From) {
		return 1
	}
	dir := filepath.Join(filepath.Dir(target), nonce)
	next, old := filepath.Join(dir, "next"), filepath.Join(dir, "previous")
	t.Phase = "failed"
	fi, e := os.Lstat(dir)
	if e != nil || !fi.IsDir() || fi.Mode().Perm() != 0700 || fi.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		_ = autoupdate.Write(statePath(cfg), t)
		return 1
	}
	defer func() {
		current, statErr := os.Lstat(dir)
		if autoupdate.Write(statePath(cfg), t) == nil && t.Phase != "rollback_failed" && statErr == nil && os.SameFile(fi, current) {
			os.Remove(next)
			os.Remove(old)
			os.Remove(dir)
		}
	}()
	var state autoupdate.State
	if autoupdate.Read(filepath.Join(root, "main.json"), &state) != nil || state.Phase != "restarting" || state.Candidate == nil || *state.Candidate != t.Candidate {
		return 1
	}
	if !identity(target, cfg, t.PID) || !regular(old) || !regular(next) || !sameFile(old, target) || checksum(old) != t.Previous || checksum(next) != t.Candidate.Digest {
		return 1
	}
	url := address(cfg)
	ids, ok := probe(context.Background(), url, t.From, true)
	if !ok || !slices.Equal(ids, t.Workers) {
		return 1
	}
	if os.Rename(next, target) != nil {
		return 1
	}
	restart := func() bool { _, err := systemctl(30*time.Second, "restart", unit); return err == nil }
	ready := func(previous bool) bool {
		version, digest := t.Candidate.AssetVersion, t.Candidate.Digest
		if previous {
			version, digest = t.From, t.Previous
		}
		return readyAfter(context.Background(), target, cfg, url, version, t.Workers, t.PID) && checksum(target) == digest
	}
	restore := func() bool {
		if !regular(old) || checksum(old) != t.Previous || checksum(target) != t.Candidate.Digest || os.Rename(old, target) != nil {
			return false
		}
		_, _ = systemctl(3*time.Second, "reset-failed", unit)
		return true
	}
	t.Phase = settle(restart, ready, restore)
	if t.Phase == "rollback_failed" {
		return 1
	}
	return 0
}
