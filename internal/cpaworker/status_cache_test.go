package cpaworker

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCurrentCandidateWaitsForBriefStatusLock(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "worker"), t.TempDir())
	if err := os.WriteFile(m.binary, []byte("snapshot"), 0700); err != nil {
		t.Fatal(err)
	}
	componentLock.Lock()
	done := make(chan error, 1)
	go func() { _, err := m.CurrentCandidate(); done <- err }()
	select {
	case err := <-done:
		componentLock.Unlock()
		t.Fatalf("只读快照在短暂占用时不应立即失败: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	componentLock.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("锁释放后快照仍未完成")
	}
}

func TestConcurrentComponentStatusDoesNotPoisonUpdates(t *testing.T) {
	m, _ := setup(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_, err := m.CurrentCandidate()
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := m.Component(t.Context(), "read"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
