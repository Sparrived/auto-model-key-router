package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpdateAuthorizationAndParams(t *testing.T) {
	a := newSelfUpdateApp(t, nil)
	const policy = `{"revision":0,"policy":{"mode":"off","interval_minutes":10,"window_start":"","window_end":"","timezone":"UTC","defer_until":""}}`
	for _, path := range []string{"/api/cpa-worker-updates", "/ui/update/automation"} {
		for _, tc := range []struct {
			method, tail, auth, body string
			code                     int
		}{
			{"GET", "", "", "", 401}, {"PUT", "", "Bearer invalid", policy, 401}, {"GET", "", "Bearer local-key", "", 200}, {"PUT", "", "Bearer local-key", strings.Replace(policy, "\"off\"", "\"off\",\"url\":\"https://invalid\"", 1), 422}, {"PUT", "", "Bearer local-key", policy, 200}, {"PUT", "", "Bearer local-key", policy, 409}, {"POST", "/check?repo=bad", "Bearer local-key", "", 422}, {"POST", "/install", "Bearer local-key", "{}", 422},
		} {
			r := httptest.NewRequest(tc.method, path+tc.tail, strings.NewReader(tc.body))
			r.Header.Set("Authorization", tc.auth)
			r.Header.Set("X-Forwarded-For", "192.0.2.42")
			w := httptest.NewRecorder()
			a.Handler().ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("%s %s %d %s", path, tc.method, w.Code, w.Body.String())
			}
		}
	}
}

type testRound func(*http.Request) (*http.Response, error)

func (f testRound) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestManagedStreamDrain(t *testing.T) {
	a := newSelfUpdateApp(t, nil)
	src, dst := io.Pipe()
	defer dst.Close()
	tr := a.managedTransport(testRound(func(*http.Request) (*http.Response, error) { return &http.Response{Body: src, StatusCode: 200}, nil }), func(string) bool { return true })
	req := httptest.NewRequest("GET", "http://127.0.0.1:9123/v1/test", nil)
	resp, e := tr.RoundTrip(req)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := a.workerGate.Drain(ctx); err == nil {
		t.Fatal("SSE 响应未关闭时不得切换")
	}
	resp.Body.Close()
	done, err := a.workerGate.Drain(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("不得复用旧连接")
	}
}
func TestVolumeWorkerNeverDowngrades(t *testing.T) {
	root := t.TempDir()
	seed := filepath.Join(root, "amkr-cpa-worker")
	if e := os.WriteFile(seed, []byte("old"), 0755); e != nil {
		t.Fatal(e)
	}
	bin, err := volumeWorker(seed, filepath.Join(root, "workers"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(bin, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	again, err := volumeWorker(seed, filepath.Join(root, "workers"))
	data, _ := os.ReadFile(again)
	if err != nil || string(data) != "new" {
		t.Fatal("镜像覆盖了卷中 Worker")
	}
}

func TestUpdateHealthAndWebSocketAdmission(t *testing.T) {
	a := newSelfUpdateApp(t, nil)
	r := httptest.NewRequest("GET", "/health/update-ready", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Forwarded", "for=192.0.2.4")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatal("代理不得读取宿主专用探针")
	}
	started, finish := make(chan struct{}), make(chan struct{})
	defer close(finish)
	h := a.admission(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-finish }))
	req := httptest.NewRequest("GET", "/v1/responses", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	go h.ServeHTTP(httptest.NewRecorder(), req)
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, e := a.mainGate.Drain(ctx); e == nil {
		t.Fatal("WebSocket 未释放时不得重启主程序")
	}
}
