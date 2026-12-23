package composeupdate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type peerKey struct{}
type broker struct {
	host   *host
	engine *engine
	gate   chan struct{}
	mu     sync.Mutex
	next   time.Time
}

func (b *broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Check credentials before Docker access. Worker children and other processes
	// with the same UID are not the current service's init process.
	peer, ok := r.Context().Value(peerKey{}).(*syscall.Ucred)
	if !ok || peer == nil || peer.Uid != 10001 || peer.Pid <= 1 {
		w.WriteHeader(403)
		return
	}
	if r.Method != "POST" || r.Host != "local" || r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" || r.ContentLength < 0 || r.ContentLength > 256 {
		w.WriteHeader(400)
		return
	}
	action := ""
	var i Intent
	switch r.RequestURI {
	case "/v1/status":
		if r.ContentLength != 0 {
			w.WriteHeader(400)
			return
		}
		action = "status"
	case "/v1/prepare", "/v1/dry-run", "/v1/cancel", "/v1/commit":
		data, err := io.ReadAll(io.LimitReader(r.Body, 257))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		i, err = decodeIntent(data)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		action = r.RequestURI[4:]
	default:
		w.WriteHeader(404)
		return
	}
	select {
	case b.gate <- struct{}{}:
		defer func() { <-b.gate }()
	default:
		w.WriteHeader(429)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	current, err := b.host.inspect(ctx)
	if err != nil || int(peer.Pid) != current.State.Pid {
		w.WriteHeader(403)
		return
	}
	var s Status
	if action == "status" {
		s = b.engine.status()
		version := current.Config.Labels["org.opencontainers.image.version"]
		digest := b.host.Releases[version].Digest
		if !digestRE.MatchString(digest) || current.Config.Image != repository+"@"+digest {
			s.Available = false
			if s.Reason == "" {
				s.Reason = "unknown_or_derived"
			}
		}
	} else {
		if action == "prepare" || action == "dry-run" {
			version := current.Config.Labels["org.opencontainers.image.version"]
			if !b.host.permits(version, i.Version, strings.TrimPrefix(current.Config.Image, repository+"@")) {
				w.WriteHeader(403)
				return
			}
			// A compromised application cannot issue a stream of pulls or fill
			// the privileged replay journal with unauthorised job identifiers.
			b.mu.Lock()
			if time.Now().Before(b.next) {
				b.mu.Unlock()
				w.WriteHeader(429)
				return
			}
			b.next = time.Now().Add(10 * time.Second)
			b.mu.Unlock()
		}
		s, err = b.engine.handle(action, i)
	}
	if err != nil {
		w.WriteHeader(409)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s)
}

// DryRun checks the trusted installation without requiring a running broker,
// persisting a transaction, or obtaining write access to Docker or the volume.
func DryRun(version string) error {
	if os.Geteuid() != 0 || !versionRE.MatchString(version) {
		return ErrRejected
	}
	p, err := loadPolicy()
	if err != nil {
		return err
	}
	h := host{policy: p, config: configRoot, state: stateRoot, run: execute}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	j := journal{Status: Status{Intent: Intent{Version: version, Scope: "patch"}, DryRun: true}}
	return h.prepare(ctx, &j, true)
}

// Run is the host-only entry point. There is no general command line or path
// passthrough, TCP listener, repository override or Docker API proxy.
func Run(mode string) error {
	if os.Geteuid() != 0 {
		return ErrRejected
	}
	syscall.Umask(0077)
	if err := trusted(configRoot, true); err != nil {
		return err
	}
	if err := trusted(stateRoot, true); err != nil {
		return err
	}
	lock, err := os.OpenFile(stateRoot+"/helper.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if mode == "recover" && errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	p, err := loadPolicy()
	if err != nil {
		return err
	}
	h := &host{policy: p, config: configRoot, state: stateRoot, run: execute}
	if err = h.validateConfig(); err != nil {
		return err
	}
	e, err := openEngine(stateRoot, h, p.Enabled)
	if err != nil {
		return err
	}
	if mode == "recover" {
		if e.status().Phase == "rollback_failed" {
			return ErrRejected
		}
		return nil
	}
	if mode != "serve" {
		return ErrRejected
	}
	if err = trusted(filepath.Dir(socketPath), true); err != nil {
		return err
	}
	if st, err := os.Lstat(socketPath); err == nil {
		if st.Mode()&os.ModeSocket == 0 || st.Sys().(*syscall.Stat_t).Uid != 0 {
			return ErrRejected
		}
		if err = os.Remove(socketPath); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	defer ln.Close()
	if err = os.Chown(socketPath, 0, 10001); err != nil {
		return err
	}
	if err = os.Chmod(socketPath, 0660); err != nil {
		return err
	}
	srv := http.Server{Handler: &broker{host: h, engine: e, gate: make(chan struct{}, 3)}, MaxHeaderBytes: 2048, ReadTimeout: 4 * time.Second, WriteTimeout: 12 * time.Second, ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		cred, err := peer(c)
		if err != nil {
			return ctx
		}
		return context.WithValue(ctx, peerKey{}, cred)
	}}
	srv.SetKeepAlivesEnabled(false)
	return srv.Serve(ln)
}
