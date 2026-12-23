package composeupdate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The journal lives outside the container and the data volume. Persist the
// rollback obligation before the first destructive operation, not afterwards.
type journal struct {
	Status
	Old, Target, PreviousVersion, OldID, ContainerID, ConfigHash string
	Workers                                                      []string
	Deadline                                                     time.Time
}

type executor interface {
	prepare(context.Context, *journal, bool) error
	check(*journal) error
	snapshot(*journal) error
	replace(*journal, bool) error
	verify(*journal, bool) error
}

type engine struct {
	mu      sync.Mutex
	dir     string
	backend executor
	current journal
	cancel  context.CancelFunc
	enabled bool
}

func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if ce := f.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(dir)
}

func openEngine(dir string, backend executor, enabled bool) (*engine, error) {
	e := &engine{dir: dir, backend: backend, enabled: enabled}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		e.current.Phase = "idle"
		return e, nil
	}
	if err != nil || json.Unmarshal(data, &e.current) != nil || !e.current.Intent.valid() {
		return nil, ErrRejected
	}
	j := e.current
	switch j.Phase {
	case "accepted", "verifying", "rolling_back":
		if j.Old == "" || j.Target == "" {
			return nil, ErrRejected
		}
		e.revert(j)
	case "prepared", "preparing":
		if err := e.save(j, "cancelled", "helper_restarted"); err != nil {
			return nil, err
		}
	case "checked", "cancelled", "rolled_back", "failed", "succeeded", "blocked", "rollback_failed":
	default:
		return nil, ErrRejected
	}
	return e, nil
}

func (e *engine) status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.view()
}

func (e *engine) view() Status {
	s := e.current.Status
	s.MaxScope = "patch"
	s.Available = e.enabled && s.Phase != "rollback_failed"
	return s
}

// Caller holds mu or the service has not started accepting requests yet.
func (e *engine) save(j journal, phase, reason string) error {
	j.Phase = phase
	j.Reason = reason
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err = atomicWrite(filepath.Join(e.dir, "state.json"), data); err != nil {
		return err
	}
	e.current = j
	return nil
}

func (e *engine) handle(action string, i Intent) (Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	j := e.current
	if !i.valid() || j.Phase == "rollback_failed" {
		return Status{}, ErrRejected
	}
	switch action {
	case "dry-run", "prepare":
		if action == "prepare" && !e.enabled {
			return Status{}, ErrRejected
		}
		switch j.Phase {
		case "preparing", "accepted", "verifying", "rolling_back":
			return Status{}, ErrRejected
		case "prepared":
			if time.Now().Before(j.Deadline) {
				return Status{}, ErrRejected
			}
		}
		// O_EXCL equivalent for the entire lifetime of this installation, including
		// rejected attempts and restarts. Only the host can create or remove IDs.
		if err := os.Mkdir(filepath.Join(e.dir, i.ID), 0700); err != nil {
			return Status{}, ErrRejected
		}
		j = journal{Status: Status{Intent: i, DryRun: action == "dry-run"}}
		if err := e.save(j, "preparing", ""); err != nil {
			return Status{}, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		e.cancel = cancel
		go func() {
			defer cancel()
			err := e.backend.prepare(ctx, &j, j.DryRun)
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.current.Phase != "preparing" || e.current.ID != i.ID {
				return
			}
			phase, reason := "prepared", ""
			if err != nil || ctx.Err() != nil {
				phase, reason = "blocked", "preflight_failed"
				var why reasonCode
				if errors.As(err, &why) {
					reason = string(why)
				}
			} else if j.DryRun {
				phase = "checked"
			}
			j.Deadline = time.Now().Add(3 * time.Minute)
			if e.save(j, phase, reason) != nil {
				e.current.Phase = "failed"
				e.current.Reason = "journal_error"
			}
		}()
	case "cancel":
		if j.Intent != i || (j.Phase != "preparing" && j.Phase != "prepared") {
			return Status{}, ErrRejected
		}
		if e.cancel != nil {
			e.cancel()
		}
		if err := e.save(j, "cancelled", ""); err != nil {
			return Status{}, err
		}
	case "commit":
		if !e.enabled || j.Intent != i || j.Phase != "prepared" || j.DryRun || time.Now().After(j.Deadline) || e.backend.check(&j) != nil {
			return Status{}, ErrRejected
		}
		if err := e.save(j, "accepted", ""); err != nil {
			return Status{}, err
		}
		go e.apply(j)
	default:
		return Status{}, ErrRejected
	}
	return e.view(), nil
}

type reasonCode string

var errAborted = errors.New("drain_or_policy_changed")

func (r reasonCode) Error() string { return string(r) }

func (e *engine) apply(j journal) {
	err := e.backend.snapshot(&j)
	if errors.Is(err, errAborted) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.save(j, "failed", "drain_or_policy_changed") != nil {
			e.current.Phase = "failed"
			e.current.Reason = "journal_error"
		}
		return
	}
	if err == nil {
		err = e.backend.replace(&j, false)
	}
	if err == nil {
		e.mu.Lock()
		err = e.save(j, "verifying", "")
		e.mu.Unlock()
		if err == nil {
			err = e.backend.verify(&j, false)
		}
	}
	e.mu.Lock()
	if err == nil && e.save(j, "succeeded", "") == nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	e.revert(j)
}

func (e *engine) revert(j journal) {
	e.mu.Lock()
	if e.save(j, "rolling_back", "cutover_failed") != nil {
		e.current.Phase = "rolling_back"
	}
	e.mu.Unlock()
	phase := "rolled_back"
	if e.backend.replace(&j, true) != nil || e.backend.verify(&j, true) != nil {
		phase = "rollback_failed"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.save(j, phase, "cutover_failed") != nil {
		e.current.Phase = "rollback_failed"
		e.current.Reason = "journal_error"
	}
}
