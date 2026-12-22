package server

import (
	"context"
	"net"
	"strings"
	"time"
)

// 管理和推理都在原连接上校验启动证明，防止 Worker 停止后端口被复用而误发密钥。
func (a *App) dialUpstream(ctx context.Context, network, address string) (net.Conn, error) {
	if strings.HasPrefix(address, "127.0.0.1:") && a.api != nil && a.api.Workers != nil {
		if id, managed := a.api.WorkerAt(address); managed {
			return a.api.Workers.DialWorker(ctx, id, address)
		}
	}
	return (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, address)
}
