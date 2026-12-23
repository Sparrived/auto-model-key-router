// Package nativeupdate 只管理原生 AMKR 的可回滚二进制事务，容器由宿主处理。
package nativeupdate

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/selfupdate"
)

const HelperFlag = "--native-update-helper"

var RunningVersion string
var stable = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
var digestRE = regexp.MustCompile(`^[a-f0-9]{64}$`)

func Container() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if os.Getenv("container") != "" || os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	for _, p := range []string{"/.dockerenv", "/run/.containerenv", "/run/systemd/container"} {
		if _, e := os.Lstat(p); e == nil {
			return true
		}
	}
	return false
}

func valid(c autoupdate.Candidate, from string) bool {
	v := c.AssetVersion
	return autoupdate.Patch(from, v) && c.Source == "native" && c.Protocol == 0 && c.SDKVersion == "" && c.Tag == "v"+v &&
		c.OS == runtime.GOOS && c.Arch == runtime.GOARCH && c.Asset == selfupdate.AssetName(v, c.OS, c.Arch) && digestRE.MatchString(c.Digest)
}

func manifestOK(text string, c autoupdate.Candidate) bool {
	d, ok := selfupdate.ParseChecksums(text, c.Asset)
	if !ok || d != c.Digest {
		return false
	}
	n := 0
	for _, s := range strings.Split(text, "\n") {
		f := strings.Fields(s)
		if len(f) >= 2 && strings.TrimPrefix(f[1], "*") == c.Asset {
			if len(f) != 2 {
				return false
			}
			n++
		}
	}
	return n == 1
}

type transaction struct {
	Candidate                    autoupdate.Candidate
	From, Previous, Nonce, Phase string
	PID                          int
	Workers                      []string
}

func statePath(cfg string) string {
	return filepath.Join(autoupdate.Directory(cfg), "native-transaction.json")
}
func Result(cfg string) (string, string) {
	var t transaction
	if !filepath.IsAbs(cfg) || autoupdate.Read(statePath(cfg), &t) != nil {
		return "", ""
	}
	return t.Candidate.AssetVersion, t.Phase
}

type drainFunc = func(context.Context) (func(), error)

func failed(msg string) autoupdate.Outcome { return autoupdate.Outcome{Phase: "failed", Reason: msg} }

// 启动命令成功不等于服务就绪。旧版也必须通过相同检查，最多恢复一次。
func settle(restart func() bool, ready func(bool) bool, restore func() bool) string {
	if restart() && ready(false) {
		return "succeeded"
	}
	if restore() && restart() && ready(true) {
		return "rolled_back"
	}
	return "rollback_failed"
}
