package autoupdate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPolicyWindow(t *testing.T) {
	p := DefaultPolicy()
	if p.Mode != "off" || p.Interval != 10 {
		t.Fatal(p)
	}
	p.Start, p.End, p.Zone = "23:30", "01:30", "Asia/Shanghai"
	if !p.valid() || !p.allowed(time.Date(2026, 12, 23, 16, 0, 0, 0, time.UTC)) || p.allowed(time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC)) {
		t.Fatal(p)
	}
	p.Zone = "../etc"
	if p.valid() {
		t.Fatal("拒绝非时区")
	}
}

func TestCoordinator(t *testing.T) {
	root := t.TempDir()
	var installs, checks atomic.Int32
	hold := make(chan struct{})
	started := make(chan struct{}, 1)
	h := Hooks{Current: func() Candidate { return Candidate{AssetVersion: "8.1.1"} }, Check: func(ctx context.Context, c Candidate) (Candidate, string, error) {
		checks.Add(1)
		return Candidate{AssetVersion: "8.1.2", Digest: strings.Repeat("a", 64)}, "8.2.0", nil
	}, Install: func(ctx context.Context, a string, c Candidate) Outcome {
		if _, auto := ctx.Value(automatic{}).(Policy); a != "install" || !auto {
			t.Errorf("自动补丁应携带策略执行安装，action=%q auto=%t", a, auto)
		}
		installs.Add(1)
		started <- struct{}{}
		select {
		case <-hold:
		case <-ctx.Done():
		}
		return Outcome{Phase: "rolled_back", Reason: "已恢复", Isolate: true}
	}}
	c := New(root, "8.1.1", nil)
	c.Register("main", h)
	c.Register("worker", h)
	c.Start()
	defer c.Close()
	p := DefaultPolicy()
	c.tick(time.Now().Add(time.Hour))
	if checks.Load() != 0 {
		t.Fatal("默认不联网")
	}
	p.Mode = "check"
	if err := c.Save("main", 0, p); err != nil {
		t.Fatal(err)
	}
	if err := c.Save("main", 0, p); !errors.Is(err, ErrBusy) {
		t.Fatal("应拒绝旧 revision")
	}
	c.tick(time.Now().Add(time.Hour))
	c.wg.Wait()
	if checks.Load() != 1 || installs.Load() != 0 {
		t.Fatal("仅检查不可安装")
	}
	p.Mode = "patch"
	if err := c.Save("main", 1, p); err != nil {
		t.Fatal(err)
	}
	c.tick(time.Now().Add(2 * time.Hour))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("补丁未执行")
	}
	if c.Submit("worker", "check") != ErrBusy {
		t.Fatal("跨通道互斥")
	}
	if unlock, err := TryLock(root); err == nil {
		unlock()
		t.Fatal("目录锁未生效")
	}
	close(hold)
	c.wg.Wait()
	c.tick(time.Now().Add(time.Hour))
	c.wg.Wait()
	if installs.Load() != 1 || c.Status("main").Quarantined != "8.1.2" {
		t.Fatal("隔离失效")
	}
	c.Close()
	other := New(root, "8.1.1", nil)
	other.Register("main", h)
	if other.Status("main").Quarantined != "8.1.2" {
		t.Fatal("未持久化")
	}
	if _, e := os.Stat(filepath.Join(root, "main.json")); e != nil {
		t.Fatal(e)
	}
}

func TestDrain(t *testing.T) {
	var g Gate
	release, _ := g.Enter()
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if _, e := g.Drain(ctx); e == nil {
		t.Fatal("在途未退出")
	}
	release()
	unlock, e := g.Drain(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	if _, ok := g.Enter(); ok {
		t.Fatal("维护期间不能新增")
	}
	unlock()
	exit, ok := g.Enter()
	if !ok {
		t.Fatal("未恢复")
	}
	exit()
}

func TestLeaseAcrossProcesses(t *testing.T) {
	if root := os.Getenv("AMKR_TEST_UPDATE_PARENT"); root != "" {
		if unlock, e := TryLock(root); e != ErrBusy {
			if unlock != nil {
				unlock()
			}
			t.Fatal(e)
		}
		return
	}
	root := t.TempDir()
	release, e := TryLock(root)
	if e != nil {
		t.Fatal(e)
	}
	defer release()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLeaseAcrossProcesses$")
	cmd.Env = append(os.Environ(), "AMKR_TEST_UPDATE_PARENT="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}

func TestCancelBackoffAndUnknownBaseline(t *testing.T) {
	c := New(t.TempDir(), "8.1.1", nil)
	now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	var count int
	started := make(chan struct{})
	c.Register("worker", Hooks{Current: func() Candidate { return Candidate{Protocol: 1} }, Check: func(ctx context.Context, _ Candidate) (Candidate, string, error) {
		count++
		switch count {
		case 1:
			return Candidate{Protocol: 1, SDKVersion: "8.1.36"}, "8.1.36", nil
		case 2:
			return Candidate{}, "", errors.New("https://not-logged.invalid/?token=test")
		}
		close(started)
		<-ctx.Done()
		return Candidate{}, "", ctx.Err()
	}, Install: func(context.Context, string, Candidate) Outcome {
		t.Error("未知基线不能自动安装")
		return Outcome{}
	}})
	p := DefaultPolicy()
	p.Mode = "patch"
	if e := c.Save("worker", 0, p); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 2; i++ {
		now = now.Add(time.Hour)
		c.tick(now)
		c.wg.Wait()
	}
	s := c.Status("worker")
	if s.NextCheck != stamp(now.Add(20*time.Minute)) || s.Quarantined != "" {
		t.Fatal(s)
	}
	b, _ := os.ReadFile(filepath.Join(c.root, "worker.json"))
	if strings.Contains(string(b), "token=test") {
		t.Fatal("泄露网络地址")
	}
	if c.Submit("worker", "check") != nil {
		t.Fatal("手动检查")
	}
	<-started
	c.Close()
	if c.Submit("worker", "check") != ErrBusy {
		t.Fatal("已关闭时不能再提交")
	}
}
