// Package cpaworker 托管宿主指定的独立 CPA Worker，不接管外部进程。
package cpaworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Spec struct {
	ID                    string
	Port                  int
	ManagementKey, APIKey string `json:"-"`
}

type Status struct {
	State string `json:"state"`
	PID   int    `json:"pid,omitempty"`
	Error string `json:"error,omitempty"`
}

type instance struct {
	spec    Spec
	digest  string
	status  Status
	port    int
	process *os.Process
	stdin   *os.File
	done    chan struct{}
	proof   string
	ready   time.Time
	retries int
	retry   *time.Timer
}

type Manager struct {
	binary, root     string
	mu               sync.Mutex
	closed           bool
	instances        map[string]*instance
	usage            func(string, []byte)
	events           map[string][]Event
	maintaining      bool
	recoveryRequired bool
	requestGate      func() (func(), bool)
	stablePeriod     time.Duration
	stageBackoff     []time.Duration
	preflight        func(string) error
	commitCheck      func() error // 隔离测试注入切换后清单落盘故障。
	cacheMu          sync.Mutex
	cacheManifest    componentManifest
	cacheCandidate   Candidate
	cacheStamp       string
	cacheReady       bool
}

func New(binary, root string) *Manager {
	return &Manager{binary: binary, root: root, instances: make(map[string]*instance), stablePeriod: 3 * time.Second,
		stageBackoff: []time.Duration{200 * time.Millisecond, 500 * time.Millisecond}}
}

var idPattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
var devicePattern = regexp.MustCompile(`^(con|prn|aux|nul|com[1-9]|lpt[1-9])$`)

func ValidID(id string) bool {
	return idPattern.MatchString(id) && !devicePattern.MatchString(id)
}

// CanCreate 不接管磁盘残留的 auth 目录；恢复旧实例必须由操作者在本机显式配置。
func (m *Manager) CanCreate(id string) bool {
	if !ValidID(id) || !filepath.IsAbs(m.root) {
		return false
	}
	if info, err := os.Lstat(m.root); err == nil && !info.IsDir() {
		return false
	}
	_, err := os.Lstat(filepath.Join(m.root, id))
	return errors.Is(err, fs.ErrNotExist)
}

// 根目录由宿主决定；实例目录不能指向兄弟目录，也不允许已有的凭据路径经链接跳出。
func instanceDir(root, id string) (string, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", fs.ErrInvalid
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer r.Close()
	if err := r.Mkdir(id, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err = r.Lstat(id)
	if err != nil || !info.IsDir() {
		return "", fs.ErrInvalid
	}
	dir := filepath.Join(root, id)
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", fs.ErrPermission
	}
	err = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && !e.Type().IsRegular() {
			return fs.ErrInvalid
		}
		return nil
	})
	return dir, err
}

// 不继承宿主的管理密钥、代理、插件和存储后端等环境变量。
func workerEnv(dir string) []string {
	env := []string{"HOME=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir, "XDG_CONFIG_HOME=" + dir}
	for _, key := range []string{"SystemRoot", "WINDIR", "LANG", "TZ"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (m *Manager) Status(id string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.instances[id]; p != nil {
		return p.status
	}
	return Status{State: "stopped"}
}

// Start 的上下文仅约束就绪等待；成功后由 Stop 或 Close 管理进程寿命。
func (m *Manager) Start(ctx context.Context, spec Spec) error {
	return m.start(ctx, spec, nil, false)
}

func (m *Manager) start(ctx context.Context, spec Spec, previous *instance, maintenance bool) error {
	if !ValidID(spec.ID) || spec.Port < 1 || spec.Port > 65535 || strings.TrimSpace(spec.APIKey) == "" || strings.TrimSpace(spec.ManagementKey) == "" || strings.ContainsAny(spec.ManagementKey, "\r\n") {
		return errors.New("CPA Worker 参数无效")
	}
	proofKey := rand.Text()
	line, _ := json.Marshal(struct {
		Proof      string `json:"proof_key"`
		Version    int    `json:"version"`
		Port       int    `json:"port"`
		Management string `json:"management_key"`
		API        string `json:"api_key"`
	}{proofKey, 1, spec.Port, spec.ManagementKey, spec.APIKey})
	// 引导行限制在一页管道缓冲内，即使子进程没有读 stdin 也不阻塞管理锁。
	if len(line) >= 4096 {
		return errors.New("CPA Worker 引导参数过长")
	}
	address := "127.0.0.1:" + strconv.Itoa(spec.Port)
	p, err := m.launch(ctx, spec, address, append(line, '\n'), proofKey, previous, maintenance)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := http.Client{
		Timeout:       time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return verifiedDial(ctx, addr, proofKey) }},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			m.stop(p, "CPA Worker 启动取消或就绪超时")
			<-p.done
			return ctx.Err()
		case <-p.done:
			return errors.New("CPA Worker 启动中止")
		case <-tick.C:
			m.mu.Lock()
			starting := p.status.State == "starting" && !m.closed
			m.mu.Unlock()
			if !starting {
				<-p.done
				return errors.New("CPA Worker 启动中止")
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/v8/management/credentials", nil)
			req.Header.Set("Authorization", "Bearer "+spec.ManagementKey)
			resp, err := client.Do(req)
			if errors.Is(err, errIdentity) {
				const reason = "CPA Worker 启动身份验证失败"
				m.stop(p, reason)
				<-p.done
				return errors.New(reason)
			}
			if err != nil {
				continue
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				// 鉴权失败不反复重试，避免触发管理面封禁。
				if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode/100 == 3 {
					const reason = "CPA Worker 管理面验证失败"
					m.stop(p, reason)
					<-p.done
					return errors.New(reason)
				}
				continue
			}
			m.mu.Lock()
			if p.status.State == "starting" && ctx.Err() == nil && !m.closed {
				p.status.State = "running"
				p.ready = time.Now()
				m.record(spec.ID, "管理面就绪")
				m.mu.Unlock()
				return nil
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) launch(ctx context.Context, spec Spec, address string, line []byte, proof string, previous *instance, maintenance bool) (*instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("CPA Worker 管理器已关闭")
	}
	if m.maintaining != maintenance || m.recoveryRequired {
		return nil, ErrComponentBusy
	}
	if previous != nil && (m.instances[spec.ID] != previous || previous.status.State != "restarting") {
		return nil, errors.New("自动重启已取消")
	}
	for id, p := range m.instances {
		if p != previous && (p.process != nil || p.status.State == "restarting") && (id == spec.ID || p.port == spec.Port) {
			return nil, errors.New("CPA Worker 实例或端口已占用")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := &instance{spec: spec, port: spec.Port, done: make(chan struct{}), proof: proof}
	if previous != nil {
		p.retries = previous.retries + 1
	}
	m.record(spec.ID, "开始启动")
	m.instances[spec.ID] = p
	fail := func(reason string) (*instance, error) {
		m.record(spec.ID, reason)
		p.status = Status{State: "failed", Error: reason}
		close(p.done)
		return nil, errors.New(reason)
	}
	if !filepath.IsAbs(m.root) || !filepath.IsAbs(m.binary) {
		return fail("CPA Worker 路径无效")
	}
	// 运行进程不能以事后被手工替换的文件作为其恢复来源。
	digest, err := localDigest(m.binary)
	if err != nil || digest == "" {
		return fail("CPA Worker 二进制不可用")
	}
	p.digest = digest
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return fail("CPA Worker 端口不可用")
	}
	defer listener.Close()
	dir, err := instanceDir(m.root, spec.ID)
	if err != nil {
		return fail("CPA Worker 实例目录不可用")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return fail("CPA Worker 管道创建失败")
	}
	defer reader.Close()
	cmd := exec.Command(m.binary)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, workerEnv(dir), reader
	handler := m.usage
	if handler != nil {
		cmd.Stdout = &usageStream{prefix: []byte("AMKR_USAGE " + proof + " "), receive: func(data []byte) { handler(spec.ID, data) }}
	}
	if ctx.Err() != nil {
		writer.Close()
		return fail("CPA Worker 启动已取消")
	}
	listener.Close()
	if err := cmd.Start(); err != nil {
		writer.Close()
		return fail("CPA Worker 进程启动失败")
	}
	if _, err := writer.Write(line); err != nil {
		writer.Close()
		cmd.Process.Kill()
		cmd.Wait()
		return fail("CPA Worker 引导失败")
	}
	p.process, p.stdin = cmd.Process, writer
	p.status = Status{State: "starting", PID: cmd.Process.Pid}
	go func() {
		_ = cmd.Wait()
		if handler != nil {
			handler(spec.ID, nil)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		crashed := p.status.State == "running" && !m.closed
		if p.status.State != "stopping" {
			p.status.Error = "CPA Worker 意外退出"
		}
		p.status.State = "stopped"
		if p.status.Error != "" {
			p.status.State = "failed"
		}
		p.status.PID = 0
		if p.status.Error != "" {
			m.record(spec.ID, p.status.Error)
		} else {
			m.record(spec.ID, "进程已停止")
		}
		writer.Close()
		p.process, p.stdin = nil, nil
		if crashed && !m.maintaining && !m.recoveryRequired {
			m.scheduleRestart(spec, p)
		}
		close(p.done)
	}()
	return p, nil
}

// 只操作本次启动取得的进程句柄；同 ID 的下一代进程不受旧请求影响。
func (m *Manager) stop(p *instance, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked(p, reason)
}

func (m *Manager) stopLocked(p *instance, reason string) {
	if p.status.State == "restarting" {
		p.retry.Stop()
		p.status = Status{State: "stopped"}
		return
	}
	if p.process == nil || p.status.State == "stopping" {
		return
	}
	p.status.State, p.status.Error = "stopping", reason
	p.stdin.Close()
	go func(process *os.Process) {
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = process.Kill()
		}
	}(p.process)
}

func (m *Manager) Stop(ctx context.Context, id string) error {
	m.mu.Lock()
	if m.maintaining {
		m.mu.Unlock()
		return ErrComponentBusy
	}
	p := m.instances[id]
	if p != nil {
		m.stopLocked(p, "")
		m.record(id, "已请求停止")
	}
	m.mu.Unlock()
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	var all []*instance
	for _, p := range m.instances {
		all = append(all, p)
	}
	m.mu.Unlock()
	for _, p := range all {
		m.stop(p, "")
	}
	for _, p := range all {
		<-p.done
	}
	return nil
}
