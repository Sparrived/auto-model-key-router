package autoupdate

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

type Policy struct {
	Mode       string `json:"mode"`
	Interval   int    `json:"interval_minutes"`
	Start      string `json:"window_start"`
	End        string `json:"window_end"`
	Zone       string `json:"timezone"`
	DeferUntil string `json:"defer_until"`
	Locked     bool   `json:"locked"`
	Exclusive  bool   `json:"exclusive_worker"`
}

func DefaultPolicy() Policy { return Policy{Mode: "off", Interval: 10, Zone: "UTC"} }
func (p Policy) valid() bool {
	if p.Mode != "off" && p.Mode != "check" && p.Mode != "patch" || p.Interval < 5 || p.Interval > 1440 || p.Zone == "" || p.Zone == "Local" || len(p.Zone) > 80 {
		return false
	}
	if _, e := time.LoadLocation(p.Zone); e != nil {
		return false
	}
	if p.Start != "" || p.End != "" {
		for _, s := range []string{p.Start, p.End} {
			if _, e := time.Parse("15:04", s); e != nil || len(s) != 5 {
				return false
			}
		}
		if p.Start == p.End {
			return false
		}
	}
	if p.DeferUntil != "" {
		if _, e := time.Parse(time.RFC3339, p.DeferUntil); e != nil {
			return false
		}
	}
	return true
}
func (p Policy) allowed(now time.Time) bool {
	if p.Locked {
		return false
	}
	if t, e := time.Parse(time.RFC3339, p.DeferUntil); e == nil && now.Before(t) {
		return false
	}
	if p.Start == "" {
		return true
	}
	loc, e := time.LoadLocation(p.Zone)
	if e != nil {
		return false
	}
	v := now.In(loc).Format("15:04")
	if p.Start < p.End {
		return v >= p.Start && v < p.End
	}
	return v >= p.Start || v < p.End
}

type Candidate struct {
	Source       string `json:"source"`
	Tag          string `json:"tag"`
	Asset        string `json:"asset"`
	AssetVersion string `json:"asset_version"`
	SDKVersion   string `json:"sdk_version,omitempty"`
	Protocol     int    `json:"protocol,omitempty"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Digest       string `json:"digest"`
}

func (a Candidate) Version() string {
	if a.Protocol != 0 || a.SDKVersion != "" {
		return a.SDKVersion
	}
	return a.AssetVersion
}

type Event struct {
	At      string `json:"at"`
	Phase   string `json:"phase"`
	Message string `json:"message"`
}
type State struct {
	Policy         Policy     `json:"policy"`
	Revision       int64      `json:"revision"`
	Phase          string     `json:"phase"`
	Current        string     `json:"current"`
	HostVersion    string     `json:"host_version"`
	Latest         string     `json:"latest,omitempty"`
	Installed      *Candidate `json:"installed,omitempty"`
	Candidate      *Candidate `json:"candidate,omitempty"`
	LastCheck      string     `json:"last_check,omitempty"`
	LastFailure    string     `json:"last_failure,omitempty"`
	LastSuccess    string     `json:"last_success,omitempty"`
	NextCheck      string     `json:"next_check,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	Quarantined    string     `json:"quarantined,omitempty"`
	Rollback       string     `json:"rollback,omitempty"`
	Installable    bool       `json:"installable"`
	DisabledReason string     `json:"disabled_reason,omitempty"`
	CanRollback    bool       `json:"can_rollback,omitempty"`
	History        []Event    `json:"history,omitempty"`
	Failures       int        `json:"failures,omitempty"`
}
type Outcome struct {
	Phase, Reason string
	Isolate       bool
}
type Hooks struct {
	Current    func() Candidate
	Capability func() (bool, string, bool)
	Check      func(context.Context, Candidate) (Candidate, string, error)
	Install    func(context.Context, string, Candidate) Outcome
	Clear      func() error
	Quarantine func() string
	Authorized func() bool
}
type channel struct {
	State
	hooks  Hooks
	path   string
	broken bool
}
type Controller struct {
	mu                    sync.Mutex
	root, version         string
	channels              map[string]*channel
	busy, closed, started bool
	ctx                   context.Context
	cancel                context.CancelFunc
	wg                    sync.WaitGroup
	loop                  sync.WaitGroup
	now                   func() time.Time
	logger                *slog.Logger
	Notify                func(name, phase string)
}

func New(root, version string, logger *slog.Logger) *Controller {
	ctx, cancel := context.WithCancel(context.Background())
	return &Controller{root: root, version: version, channels: map[string]*channel{}, ctx: ctx, cancel: cancel, now: time.Now, logger: logger}
}
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
func (c *Controller) Register(name string, h Hooks) {
	x := &channel{hooks: h, path: filepath.Join(c.root, name+".json"), State: State{Policy: DefaultPolicy(), Phase: "idle"}}
	if c.root != "" {
		if e := Read(x.path, &x.State); !errors.Is(e, os.ErrNotExist) && (e != nil || !x.Policy.valid()) {
			x.broken = true
			x.State = State{Phase: "failed", Reason: ErrStorage.Error(), Policy: DefaultPolicy()}
		}
	}
	x.HostVersion = c.version
	if x.Policy.Mode != "off" {
		next, _ := time.Parse(time.RFC3339, x.NextCheck)
		if !next.After(c.now()) {
			x.NextCheck = stamp(c.now().Add(time.Duration(3+rand.IntN(28)) * time.Second))
		}
	}
	if x.Phase == "checking" {
		x.Phase = "idle"
	}
	c.channels[name] = x
}
func (c *Controller) Status(name string) State {
	c.mu.Lock()
	x := c.channels[name]
	s := x.State
	s.History = append([]Event(nil), s.History...)
	broken := x.broken
	c.mu.Unlock()
	if x.hooks.Current != nil {
		v := x.hooks.Current()
		s.Installed = &v
		s.Current = v.Version()
	}
	s.Installable = true
	if x.hooks.Capability != nil {
		s.Installable, s.DisabledReason, s.CanRollback = x.hooks.Capability()
	}
	if x.hooks.Quarantine != nil {
		if q := x.hooks.Quarantine(); q != "" {
			s.Quarantined = q
		}
	}
	if broken {
		s.Installable = false
		s.DisabledReason = ErrStorage.Error()
	}
	return s
}

func (c *Controller) Policy(name string) Policy {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channels[name].Policy
}
func (c *Controller) Phase(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channels[name].Phase
}
func (c *Controller) Recovered(name string, r Outcome) {
	x := c.channels[name]
	c.record(x, r.Phase, r.Reason, func(s *State) {
		if r.Isolate && s.Candidate != nil {
			s.Quarantined = s.Candidate.Version()
		}
		if r.Phase == "succeeded" {
			s.Candidate = nil
		}
		if r.Phase == "rolled_back" || r.Phase == "rollback_failed" {
			s.Rollback = r.Reason
		}
	})
}

func (c *Controller) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.started {
		return
	}
	c.started = true
	c.loop.Add(1)
	go func() {
		defer c.loop.Done()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				c.tick(c.now())
			case <-c.ctx.Done():
				return
			}
		}
	}()
}
func (c *Controller) Close() {
	c.mu.Lock()
	c.closed = true
	c.cancel()
	c.mu.Unlock()
	c.loop.Wait()
	c.wg.Wait()
}
func (c *Controller) tick(now time.Time) {
	for _, name := range []string{"worker", "main"} {
		c.mu.Lock()
		x := c.channels[name]
		due := false
		if x != nil && x.Policy.Mode != "off" && x.Phase != "rollback_failed" && x.Phase != "restarting" {
			t, _ := time.Parse(time.RFC3339, x.NextCheck)
			due = !now.Before(t)
		}
		c.mu.Unlock()
		if due {
			_ = c.submit(name, "auto")
		}
	}
}

// An OS lease spans the transaction. Neither config, runtime nor process-table
// mutexes are held during network I/O. Contenders return 409 instead of waiting.
func (c *Controller) acquire() (func(), error) {
	if c.closed || c.busy || c.channels["main"] != nil && c.channels["main"].Phase == "restarting" {
		return nil, ErrBusy
	}
	unlock, err := TryLock(c.root)
	if err != nil {
		return nil, err
	}
	c.busy = true
	return func() { unlock(); c.mu.Lock(); c.busy = false; c.mu.Unlock() }, nil
}
func (c *Controller) Lease() (func(), error) { c.mu.Lock(); defer c.mu.Unlock(); return c.acquire() }
func (c *Controller) Save(name string, rev int64, p Policy) error {
	if !p.valid() || name == "main" && p.Exclusive {
		return ErrInvalid
	}
	unlock, e := c.Lease()
	if e != nil {
		return e
	}
	defer unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	x := c.channels[name]
	if x == nil || x.broken {
		return ErrStorage
	}
	if x.Revision != rev {
		return ErrBusy
	}
	var disk State
	if e := Read(x.path, &disk); e != nil && !errors.Is(e, os.ErrNotExist) {
		return ErrStorage
	}
	if disk.Revision != rev {
		return ErrBusy
	}
	next := x.State
	next.Policy = p
	next.Revision++
	next.NextCheck = ""
	if p.Mode != "off" {
		next.NextCheck = stamp(c.now().Add(time.Duration(3+rand.IntN(28)) * time.Second))
	}
	if Write(x.path, next) != nil {
		return ErrStorage
	}
	x.State = next
	return nil
}
func (c *Controller) Submit(name, action string) error { return c.submit(name, action) }
func (c *Controller) submit(name, action string) error {
	c.mu.Lock()
	x := c.channels[name]
	if x == nil || x.broken {
		c.mu.Unlock()
		return ErrStorage
	}
	if x.Phase == "restarting" || x.Phase == "rollback_failed" && action != "clear" {
		c.mu.Unlock()
		return ErrBusy
	}
	if action == "auto" && x.Policy.Mode == "off" || action == "install" && (x.Policy.Locked || x.Candidate == nil) {
		c.mu.Unlock()
		return ErrInvalid
	}
	release, e := c.acquire()
	if e != nil {
		c.mu.Unlock()
		return e
	}
	var disk State
	if err := Read(x.path, &disk); err == nil && (disk.Revision != x.Revision || disk.Quarantined != x.Quarantined || disk.Policy != x.Policy || disk.Phase == "rollback_failed" && action != "clear") {
		c.mu.Unlock()
		release()
		return ErrBusy
	} else if err != nil && (!errors.Is(err, os.ErrNotExist) || x.Revision != 0) {
		c.mu.Unlock()
		release()
		return ErrStorage
	}
	c.wg.Add(1)
	x.Phase = "pending"
	c.mu.Unlock()
	go func() { defer c.wg.Done(); defer release(); c.execute(x, action) }()
	return nil
}

func (c *Controller) record(x *channel, phase, msg string, edit func(*State)) bool {
	if c.Notify != nil && (phase == "succeeded" || phase == "failed" || phase == "rolled_back" || phase == "rollback_failed") {
		defer c.Notify(strings.TrimSuffix(filepath.Base(x.path), ".json"), phase)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	s := &x.State
	if edit != nil {
		edit(s)
	}
	s.Phase = phase
	s.Reason = msg
	switch phase {
	case "failed", "rolled_back", "rollback_failed":
		s.LastFailure = stamp(now)
		s.Failures = min(6, s.Failures+1)
	case "checking", "installing", "restarting":
	default:
		s.Failures = 0
		if phase == "succeeded" || phase == "current" || phase == "available" {
			s.LastSuccess = stamp(now)
		}
	}
	if s.Policy.Mode != "off" {
		s.NextCheck = stamp(now.Add(min(24*time.Hour, time.Duration(s.Policy.Interval)*time.Minute<<s.Failures)))
	}
	if phase != "checking" {
		s.History = append(s.History, Event{stamp(now), phase, msg})
		if len(s.History) > 30 {
			s.History = s.History[len(s.History)-30:]
		}
	}
	if Write(x.path, s) != nil {
		x.broken = true
		s.Phase = "failed"
		s.Reason = ErrStorage.Error()
		return false
	}
	if c.logger != nil {
		level := slog.LevelInfo
		if s.Failures > 0 {
			level = slog.LevelWarn
		}
		c.logger.Log(context.Background(), level, "更新任务", "channel", filepath.Base(x.path), "phase", phase, "result", msg)
	}
	return true
}

var versionRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

func Patch(from, to string) bool {
	return versionRE.MatchString(from) && versionRE.MatchString(to) && from[:strings.LastIndexByte(from, '.')] == to[:strings.LastIndexByte(to, '.')] && updatecheck.IsNewerVersion(to, from)
}
func (c *Controller) execute(x *channel, action string) {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Minute)
	defer cancel()
	h := x.hooks
	fail := func(msg string) { c.record(x, "failed", msg, nil) }
	if h.Authorized != nil && !h.Authorized() {
		c.record(x, "deferred", "权限或运行条件已变化", nil)
		return
	}
	if action == "clear" {
		if h.Clear != nil && h.Clear() != nil {
			c.record(x, "rollback_failed", "无法解除隔离，请先人工检查事务日志", nil)
			return
		}
		c.record(x, "idle", "已手动解除隔离", func(s *State) { s.Quarantined = ""; s.Candidate = nil })
		return
	}
	local := h.Current()
	current := local.Version()
	prior := x.Candidate
	var target Candidate
	if action != "rollback" {
		if !c.record(x, "checking", "检查官方稳定版", func(s *State) { s.LastCheck = stamp(c.now()) }) {
			return
		}
		v, latest, e := h.Check(ctx, local)
		if e != nil {
			if c.logger != nil {
				c.logger.Log(context.Background(), slog.LevelWarn, "更新检查未完成详情", "channel", filepath.Base(x.path), "error", updatecheck.SafeErrorText(e, 240))
			}
			var public PublicError
			if errors.As(e, &public) {
				fail(string(public))
			} else {
				fail("检查未完成，请检查网络、发布资产、平台或版本身份")
			}
			return
		}
		target = v
		if prior != nil && prior.Tag != "" && prior.Tag == v.Tag && prior.Digest != v.Digest {
			fail("相同标签的摘要已改变，拒绝更新")
			return
		}
		phase, msg := "available", "发现可用版本"
		if action == "auto" && x.Policy.Mode == "patch" {
			phase = "checking"
		}
		if v.Version() == "" {
			phase, msg = "current", "未发现可安装补丁"
			if versionRE.MatchString(latest) && updatecheck.IsNewerVersion(latest, current) {
				phase, msg = "available", "有新版本，需人工确认版本跨度或安装方式"
			}
		}
		if !c.record(x, phase, msg, func(s *State) {
			s.Current = current
			s.LastCheck = stamp(c.now())
			s.Latest = latest
			s.Candidate = nil
			if v.Version() != "" {
				s.Candidate = &v
			}
		}) {
			return
		}
		if action == "check" || v.Version() == "" || action == "auto" && x.Policy.Mode != "patch" {
			return
		}
		if action == "install" && (prior == nil || *prior != v) {
			c.record(x, "deferred", "候选已变化，请重新确认", nil)
			return
		}
		if action == "auto" && (!Patch(current, v.Version()) || !x.Policy.allowed(c.now())) {
			c.record(x, "deferred", "非补丁、已锁定、暂缓或不在维护窗口", nil)
			return
		}
		if x.Quarantined == v.Version() || h.Quarantine != nil && h.Quarantine() == v.Version() {
			c.record(x, "deferred", "目标版本已隔离", nil)
			return
		}
	}
	if h.Capability != nil {
		if ok, reason, _ := h.Capability(); !ok {
			c.record(x, "deferred", reason, nil)
			return
		}
	}
	if !c.record(x, "installing", "准备校验和维护", nil) {
		return
	}
	if action == "auto" {
		ctx = context.WithValue(ctx, automatic{}, x.Policy)
		action = "install"
	}
	if ctx.Err() != nil || h.Authorized != nil && !h.Authorized() {
		c.record(x, "deferred", "权限已变更或任务正在关闭", nil)
		return
	}
	result := h.Install(ctx, action, target)
	c.record(x, result.Phase, result.Reason, func(s *State) {
		if result.Isolate {
			s.Quarantined = target.Version()
		}
		if action == "rollback" && result.Phase == "succeeded" {
			s.Quarantined = current
			s.Rollback = result.Reason
		}
		if result.Phase == "rolled_back" || result.Phase == "rollback_failed" {
			s.Rollback = result.Reason
		}
		if result.Phase == "succeeded" {
			s.Candidate = nil
		}
	})
}

type PublicError string

type automatic struct{}

// 下载和排空可能跨过维护窗口，真正停服前再检查一次。
func WithinWindow(ctx context.Context) bool {
	p, auto := ctx.Value(automatic{}).(Policy)
	return !auto || p.allowed(time.Now())
}

func (p PublicError) Error() string { return string(p) }
