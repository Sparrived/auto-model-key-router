//go:build !linux

package composeupdate

import (
	"context"
	"net"
)

func connect(context.Context, string) (net.Conn, error) { return nil, ErrUnavailable }
func Run(string) error                                  { return ErrUnavailable }
func DryRun(string) error                               { return ErrUnavailable }
func syncDir(string) error                              { return nil }
