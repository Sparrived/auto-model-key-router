package cpaworker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const badBuild = "\nAMKR-SECOND-REJECTS\n"

func isolatedGroup(t *testing.T) (*Manager, []Spec) {
	t.Helper()
	m, one := setup(t)
	bin, err := os.ReadFile(m.binary)
	if err != nil {
		t.Fatal(err)
	}
	m.binary = filepath.Join(t.TempDir(), "worker.exe")
	m.stablePeriod = 350 * time.Millisecond
	if err := os.WriteFile(m.binary, bin, 0700); err != nil {
		t.Fatal(err)
	}
	one.ID = "first"
	specs := []Spec{one}
	for _, id := range []string{"second", "third"} {
		_, s := setup(t)
		s.ID = id
		specs = append(specs, s)
	}
	for _, s := range specs {
		if err := m.Start(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Stop(t.Context(), "third"); err != nil {
		t.Fatal(err)
	}
	return m, specs
}

func stagedTestBinary(t *testing.T, m *Manager, marker string) (string, Candidate) {
	t.Helper()
	b, err := os.ReadFile(m.binary)
	if err != nil {
		t.Fatal(err)
	}
	path := m.binary + ".test-stage"
	if err := os.WriteFile(path, append(b, marker...), 0700); err != nil {
		t.Fatal(err)
	}
	d, err := localDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, Candidate{Version: "8.1.99", Digest: d}
}

func assertGroup(t *testing.T, m *Manager, digest string) {
	t.Helper()
	if got, err := localDigest(m.binary); err != nil || got != digest {
		t.Fatalf("二进制摘要不一致: %s %v", got, err)
	}
	for _, id := range []string{"first", "second"} {
		if !m.Probe(t.Context(), id) {
			t.Fatal(id, m.Status(id))
		}
	}
	if m.Status("third").State != "stopped" {
		t.Fatal("意外启动原已停止的实例")
	}
}

func TestSharedWorkerTransaction(t *testing.T) {
	for _, tc := range []struct{ name, marker string }{{"commit", "\nAMKR-GOOD\n"}, {"second_fails", badBuild}} {
		t.Run(tc.name, func(t *testing.T) {
			m, specs := isolatedGroup(t)
			old, _ := m.inspectComponent()
			stage, next := stagedTestBinary(t, m, tc.marker)
			before := []int{m.Status("first").PID, m.Status("second").PID}
			released := 0
			err := m.coordinate(t.Context(), stage, old, next, false, func(ctx context.Context) (func(), error) {
				assertGroup(t, m, old.Current.Digest)
				if !errors.Is(m.Start(ctx, specs[2]), ErrComponentBusy) || !errors.Is(m.Stop(ctx, "first"), ErrComponentBusy) {
					t.Fatal("维护中允许改变运行集合")
				}
				return func() { released++ }, nil
			})
			if released != 1 {
				t.Fatal("未正确释放排空门")
			}
			want := next.Digest
			if tc.marker == badBuild {
				if !errors.Is(err, ErrUpdateRolledBack) || !m.IsQuarantined(next) {
					t.Fatalf("没有整组回滚或隔离: %v", err)
				}
				for _, s := range specs[:2] {
					if _, err := os.Stat(filepath.Join(m.root, s.ID, "candidate-start")); err != nil {
						t.Fatal(err)
					}
				}
				want = old.Current.Digest
			} else if err != nil {
				t.Fatal(err)
			}
			assertGroup(t, m, want)
			if _, err := os.Stat(m.journalPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("事务未闭环: %v", err)
			}
			t.Logf("原 PID=%v 恢复 PID=[%d %d] 停止实例=%s 结果=%v", before, m.Status("first").PID, m.Status("second").PID, m.Status("third").State, err)
		})
	}
}

func TestDrainDeferredNoStop(t *testing.T) {
	m, _ := isolatedGroup(t)
	old, _ := m.inspectComponent()
	stage, next := stagedTestBinary(t, m, "good")
	pid := m.Status("first").PID
	err := m.coordinate(t.Context(), stage, old, next, false, func(context.Context) (func(), error) { return nil, context.DeadlineExceeded })
	if !errors.Is(err, ErrUpdateDeferred) || pid != m.Status("first").PID {
		t.Fatalf("排空失败后不应停止实例 %v", err)
	}
	assertGroup(t, m, old.Current.Digest)
}

func TestHistoryRotation(t *testing.T) {
	m, build := componentTestManager(t)
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		f := releaseFixture{t: t, version: "8.0." + n, data: build("8.1."+n, false)}
		if _, err := m.component(t.Context(), "install", f); err != nil {
			t.Fatal(err)
		}
	}
	st, err := m.Component(t.Context(), "read")
	if err != nil || len(st.History) != 3 || st.History[2].Version != "8.0.2" {
		t.Fatalf("历史保留错误: %+v %v", st, err)
	}
	files, _ := os.ReadDir(filepath.Dir(m.binary))
	n := 0
	for _, f := range files {
		if strings.Contains(f.Name(), ".previous-") {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("遗留了 %d 份文件", n)
	}
}

func TestPostSwitchWriteFailure(t *testing.T) {
	for _, breakBackup := range []bool{false, true} {
		m, _ := isolatedGroup(t)
		old, _ := m.inspectComponent()
		stage, next := stagedTestBinary(t, m, "new")
		m.commitCheck = func() error {
			if breakBackup {
				if err := os.Remove(m.backup(old.Current)); err != nil {
					t.Fatal(err)
				}
			}
			return os.ErrPermission
		}
		err := m.coordinate(t.Context(), stage, old, next, false, func(context.Context) (func(), error) { return func() {}, nil })
		if breakBackup {
			if !errors.Is(err, ErrRecoveryRequired) || m.ClearQuarantine() != ErrRecoveryRequired {
				t.Fatal("回退失败不得继续", err)
			}
			continue
		}
		if !errors.Is(err, ErrUpdateRolledBack) {
			t.Fatal(err)
		}
		assertGroup(t, m, old.Current.Digest)
	}
}

func TestWorkerDiskAndManifestFaults(t *testing.T) {
	m, _ := isolatedGroup(t)
	old, _ := m.inspectComponent()
	stage, next := stagedTestBinary(t, m, "disk")
	m.preflight = func(string) error { return os.ErrPermission }
	pid := m.Status("first").PID
	if e := m.coordinate(t.Context(), stage, old, next, false, func(context.Context) (func(), error) { t.Fatal("空间不足不得排空"); return nil, nil }); e == nil || pid != m.Status("first").PID {
		t.Fatal(e)
	}
	m.preflight = nil
	if err := os.WriteFile(m.manifestPath(), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if e := m.coordinate(t.Context(), stage, old, next, false, func(context.Context) (func(), error) { t.Fatal("清单损坏不得停服"); return nil, nil }); e == nil {
		t.Fatal("未拒绝损坏清单")
	}
	assertGroup(t, m, old.Current.Digest)
}

// 模拟 rename 成功、稳定期还未提交时宿主断电：下次启动只恢复日志内原运行集合。
func TestRecoverInterruptedSwap(t *testing.T) {
	m, specs := isolatedGroup(t)
	old, err := m.inspectComponent()
	if err != nil {
		t.Fatal(err)
	}
	stage, target := stagedTestBinary(t, m, badBuild)
	old.Current.Version = "8.0.0"
	if err = m.saveManifest(old); err != nil {
		t.Fatal(err)
	}
	j := updateJournal{Phase: "switching", Old: old, Target: target, HadManifest: true}
	for _, s := range specs[:2] {
		j.Running = append(j.Running, intent{s.ID, s.Port})
	}
	if err = m.retain(old.Current); err != nil {
		t.Fatal(err)
	}
	if err = writeState(m.journalPath(), j); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(m.journalPath()); err != nil || strings.Contains(string(b), "test-api") || strings.Contains(string(b), "test-mgmt") {
		t.Fatal("事务日志泄露密钥", err)
	}
	m.Close()
	if err = os.Rename(stage, m.binary); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(m.root, "first", "changed-state")
	if err = os.WriteFile(marker, []byte("newest"), 0600); err != nil {
		t.Fatal(err)
	}
	// 没有第二个实例的安全恢复源时，不抢占配置或启动任何进程。
	bad := New(m.binary, m.root)
	defer bad.Close()
	if handled, e := bad.RecoverUpdate(t.Context(), specs[:1]); !handled || !errors.Is(e, ErrRecoveryRequired) || bad.Status("first").PID != 0 {
		t.Fatal(handled, e)
	}
	restarted := New(m.binary, m.root)
	defer restarted.Close()
	restarted.stablePeriod = 100 * time.Millisecond
	if handled, e := restarted.RecoverUpdate(t.Context(), specs); !handled || e != nil {
		t.Fatal(handled, e)
	}
	assertGroup(t, restarted, old.Current.Digest)
	if b, e := os.ReadFile(marker); e != nil || string(b) != "newest" || !restarted.IsQuarantined(target) {
		t.Fatal("状态文件被回写或失败版未隔离", e)
	}
	if handled, e := restarted.RecoverUpdate(t.Context(), nil); handled || e != nil {
		t.Fatal("幂等恢复失败", handled, e)
	}
	if got, e := restarted.inspectComponent(); e != nil || got.Current != old.Current {
		t.Fatal(got, e)
	}
}

func TestLegacyHistoryAndUnsafePaths(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "worker.exe"), t.TempDir())
	if err := os.WriteFile(m.binary, []byte("current"), 0700); err != nil {
		t.Fatal(err)
	}
	prev := m.binary + ".old"
	if err := os.WriteFile(prev, []byte("previous"), 0700); err != nil {
		t.Fatal(err)
	}
	a, _ := localDigest(m.binary)
	b, _ := localDigest(prev)
	legacy := componentManifest{Current: Candidate{Version: "8.0.0", Digest: a}, Previous: Candidate{Version: "7.9.9", Digest: b}}
	if err := os.Rename(prev, m.backup(legacy.Previous)); err != nil {
		t.Fatal(err)
	}
	if err := m.saveManifest(legacy); err != nil {
		t.Fatal(err)
	}
	st, e := m.Component(t.Context(), "read")
	if e != nil || len(st.History) != 1 || st.RollbackVersion != "7.9.9" {
		t.Fatal(st, e)
	}
	if err := os.Mkdir(m.journalPath(), 0700); err != nil {
		t.Fatal(err)
	}
	if _, e := m.Component(t.Context(), "rollback"); !errors.Is(e, ErrRecoveryRequired) {
		t.Fatalf("错误覆盖异常日志: %v", e)
	}
	legacy.Previous.Digest = "../worker.exe"
	if err := m.saveManifest(legacy); err != nil {
		t.Fatal(err)
	}
	if st, e = m.Component(t.Context(), "read"); e != nil || st.CanRollback {
		t.Fatal(st, e)
	}
}
