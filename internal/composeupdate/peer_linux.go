package composeupdate

import (
	"context"
	"net"
	"syscall"
)

func peer(c net.Conn) (*syscall.Ucred, error) {
	unix, ok := c.(*net.UnixConn)
	if !ok {
		return nil, ErrRejected
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *syscall.Ucred
	var inner error
	err = raw.Control(func(fd uintptr) {
		cred, inner = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil {
		return nil, err
	}
	return cred, inner
}

func connect(ctx context.Context, path string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	cred, err := peer(c)
	if err != nil || cred.Uid != 0 {
		c.Close()
		return nil, ErrRejected
	}
	return c, nil
}
