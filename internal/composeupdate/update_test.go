package composeupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var intent = Intent{ID: strings.Repeat("a", 32), Version: "8.1.2", Scope: "patch"}

func TestNoHelper(t *testing.T) {
	_, err := (Client{socket: filepath.Join(t.TempDir(), "absent.sock")}).Status(t.Context())
	if err == nil {
		t.Fatal("missing helper must not grant update")
	}
}

func TestIntent(t *testing.T) {
	for _, v := range []string{"8.1.1", "8.2.0", "9.0.0", "8.1.2-rc.1", "v8.1.2", "8.1.02", "8.1.3;id"} {
		if patch("8.1.1", v) {
			t.Fatalf("accepted %q", v)
		}
	}
	if !patch("8.1.1", "8.1.10") {
		t.Fatal("patch compared lexically")
	}
	for _, v := range []string{`{"id":"bad","version":"8.1.2","scope":"patch"}`, `{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":"8.1.2","scope":"major"}`, `{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","version":"8.1.2","scope":"patch","command":"up"}`} {
		if _, err := decodeIntent([]byte(v)); err == nil {
			t.Fatal("unsafe intent", v)
		}
	}
}

type simulation struct {
	calls []string
	fail  string
	ready bool
}

func (f *simulation) step(k string) error {
	f.calls = append(f.calls, k)
	if k == f.fail {
		return errors.New("private docker stderr")
	}
	return nil
}
func (f *simulation) prepare(ctx context.Context, j *journal, dry bool) error {
	j.Old = "sha256:" + strings.Repeat("1", 64)
	j.Target = "sha256:" + strings.Repeat("2", 64)
	if dry {
		return f.step("dry")
	}
	return f.step("pull")
}
func (f *simulation) check(*journal) error {
	if !f.ready {
		return errors.New("busy")
	}
	return nil
}
func (f *simulation) snapshot(*journal) error { return f.step("snapshot") }
func (f *simulation) replace(_ *journal, rollback bool) error {
	if rollback {
		return f.step("rollback")
	}
	return f.step("recreate")
}
func (f *simulation) verify(_ *journal, rollback bool) error {
	if rollback {
		return f.step("old_ready")
	}
	return f.step("new_ready")
}

func waitPhase(t *testing.T, e *engine, phase string) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		s := e.status()
		if s.Phase == phase {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("want %s got %+v", phase, e.status())
}

func TestIndependentRecovery(t *testing.T) {
	for _, tc := range []struct{ fail, phase, want string }{
		{"pull", "blocked", "pull"}, {"snapshot", "rolled_back", "pull,snapshot,rollback,old_ready"},
		{"new_ready", "rolled_back", "pull,snapshot,recreate,new_ready,rollback,old_ready"},
		{"", "succeeded", "pull,snapshot,recreate,new_ready"},
	} {
		t.Run(tc.fail+tc.phase, func(t *testing.T) {
			dir := t.TempDir()
			fake := &simulation{fail: tc.fail, ready: true}
			e, err := openEngine(dir, fake, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.handle("prepare", intent); err != nil {
				t.Fatal(err)
			}
			if tc.fail != "pull" {
				waitPhase(t, e, "prepared")
				if _, err = e.handle("commit", intent); err != nil {
					t.Fatal(err)
				}
			}
			waitPhase(t, e, tc.phase)
			if got := strings.Join(fake.calls, ","); got != tc.want {
				t.Fatal(got)
			}
			restored, err := openEngine(dir, fake, true)
			if err != nil || restored.status().Phase != tc.phase {
				t.Fatal("lost durable result", err)
			}
			if _, err = restored.handle("prepare", intent); err == nil {
				t.Fatal("accepted replay after restart")
			}
			if _, err = restored.handle("commit", intent); err == nil {
				t.Fatal("accepted duplicate commit")
			}
			if strings.Contains(restored.status().Reason, "private") {
				t.Fatal("leaked command stderr")
			}
		})
	}
}

func TestDryRunAuthorizationAndDrain(t *testing.T) {
	dir := t.TempDir()
	fake := &simulation{}
	e, err := openEngine(dir, fake, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.handle("prepare", intent); err == nil {
		t.Fatal("unapproved")
	}
	if _, err = e.handle("dry-run", intent); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, e, "checked")
	e, err = openEngine(dir, fake, true)
	if err != nil {
		t.Fatal(err)
	}
	next := intent
	next.ID = strings.Repeat("b", 32)
	if _, err = e.handle("prepare", next); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, e, "prepared")
	if _, err = e.handle("commit", intent); err == nil {
		t.Fatal("mismatched intent")
	}
	if _, err = e.handle("commit", next); err == nil {
		t.Fatal("pending requests must block cutover")
	}
	if strings.Join(fake.calls, ",") != "dry,pull" {
		t.Fatal(fake.calls)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = openEngine(dir, fake, true); err == nil {
		t.Fatal("invalid state cannot be ignored")
	}
}

func TestFailedRollbackRemainsBlocked(t *testing.T) {
	dir := t.TempDir()
	fake := &simulation{fail: "old_ready"}
	e, err := openEngine(dir, fake, true)
	if err != nil {
		t.Fatal(err)
	}
	e.revert(journal{Status: Status{Intent: intent}})
	restored, err := openEngine(dir, fake, true)
	if err != nil {
		t.Fatal(err)
	}
	if s := restored.status(); s.Phase != "rollback_failed" || s.Available {
		t.Fatal(s)
	}
	next := intent
	next.ID = strings.Repeat("c", 32)
	if _, err = restored.handle("prepare", next); err == nil {
		t.Fatal("failed rollback must require operator intervention")
	}
}
