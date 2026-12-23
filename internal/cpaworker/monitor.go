package cpaworker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// 在同一条 TCP 连接完成挑战和后续密钥传输。若进程在握手后退出，不能重连到未验证端口。
func verifiedDial(ctx context.Context, address, key string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp4", address)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	challenge := rand.Text()
	probe, _ := http.NewRequestWithContext(ctx, "GET", "http://"+address+"/v8/management/credentials", nil)
	probe.Header.Set("X-AMKR-Challenge", challenge)
	if err := probe.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(io.LimitReader(conn, 32768))
	resp, err := http.ReadResponse(reader, probe)
	if err != nil {
		conn.Close()
		return nil, err
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(challenge))
	if resp.StatusCode != 204 || resp.Close || reader.Buffered() != 0 || !hmac.Equal([]byte(resp.Header.Get("X-AMKR-Proof")), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		conn.Close()
		return nil, errIdentity
	}
	resp.Body.Close()
	conn.SetDeadline(time.Time{})
	return conn, nil
}

var errIdentity = errors.New("CPA Worker 身份无效")

func (m *Manager) DialWorker(ctx context.Context, id, address string) (net.Conn, error) {
	m.mu.Lock()
	p := m.instances[id]
	if p == nil || p.status.State != "running" || address != "127.0.0.1:"+strconv.Itoa(p.port) {
		m.mu.Unlock()
		return nil, errIdentity
	}
	key := p.proof
	m.mu.Unlock()
	return verifiedDial(ctx, address, key)
}

// 管理请求的租约直到连接关闭才归还，覆盖响应体读取，而不是只保护拨号。
func (m *Manager) SetRequestGate(gate func() (func(), bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestGate = gate
}

type leasedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *leasedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }

func (m *Manager) Client(id string, timeout time.Duration) *http.Client {
	t := &http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		m.mu.Lock()
		gate := m.requestGate
		m.mu.Unlock()
		if gate == nil {
			return m.DialWorker(ctx, id, addr)
		}
		release, ok := gate()
		if !ok {
			return nil, ErrComponentBusy
		}
		conn, err := m.DialWorker(ctx, id, addr)
		if err != nil {
			release()
			return nil, err
		}
		return &leasedConn{Conn: conn, release: release}, nil
	}}
	return &http.Client{Timeout: timeout, Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Probe 不发凭据，只询问本次启动的实例身份，不能替代模型可用性检查。
func (m *Manager) Probe(ctx context.Context, id string) bool {
	m.mu.Lock()
	p := m.instances[id]
	if p == nil || p.status.State != "running" {
		m.mu.Unlock()
		return false
	}
	port, key := p.port, p.proof
	m.mu.Unlock()
	conn, err := verifiedDial(ctx, "127.0.0.1:"+strconv.Itoa(port), key)
	if err != nil {
		return false
	}
	conn.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instances[id] == p && p.status.State == "running"
}

func (m *Manager) SetUsageHandler(handler func(string, []byte)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage = handler
}

// stdout 还可能混有 SDK 自身的打印。只处理本次启动的完整帧，不把原始输出写入日志。
type usageStream struct {
	prefix, line []byte
	drop         bool
	receive      func([]byte)
}

func (s *usageStream) Write(data []byte) (int, error) {
	for _, b := range data {
		if b == '\n' {
			if !s.drop && bytes.HasPrefix(s.line, s.prefix) {
				s.receive(bytes.Clone(s.line[len(s.prefix):]))
			}
			s.line = s.line[:0]
			s.drop = false
		} else if len(s.line) >= 16384 {
			s.drop = true
		} else {
			s.line = append(s.line, b)
		}
	}
	return len(data), nil
}

type Event struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// 只在持锁期间写入固定事件；不保留子进程 stderr 或请求正文。
func (m *Manager) record(id, message string) {
	if m.events == nil {
		m.events = make(map[string][]Event)
	}
	list := append(m.events[id], Event{time.Now().UTC(), message})
	m.events[id] = list[max(0, len(list)-50):]
}

func (m *Manager) Events(id string) []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Event{}, m.events[id]...)
}

// 仅已经就绪的进程意外退出时恢复。启动失败、主动停止、健康探测失败都不重试。
func (m *Manager) scheduleRestart(spec Spec, p *instance) {
	if time.Since(p.ready) >= 10*time.Minute {
		p.retries = 0
	}
	delays := [...]int{2, 5, 15, 30}
	if p.retries >= len(delays) {
		m.record(spec.ID, "连续异常退出，已暂停自动恢复")
		return
	}
	seconds := delays[p.retries]
	p.status.State = "restarting"
	m.record(spec.ID, fmt.Sprintf("%d 秒后自动重启", seconds))
	p.retry = time.AfterFunc(time.Duration(seconds)*time.Second, func() { _ = m.start(context.Background(), spec, p, false) })
}
