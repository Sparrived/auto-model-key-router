//go:build !linux

package nativeupdate

import (
	"context"
	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
)

const unsupported = "原生程序自动安装仅支持 Linux systemd 用户服务；请按当前安装方式手动升级"

func Available(string) (bool, string) { return false, unsupported }
func Install(context.Context, string, autoupdate.Candidate, drainFunc) autoupdate.Outcome {
	return failed(unsupported)
}
func Helper(string, string) int       { return 1 }
func Recover(context.Context, string) {}
