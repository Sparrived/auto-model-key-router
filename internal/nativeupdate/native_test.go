package nativeupdate

import (
	"github.com/Sparrived/auto-model-key-router/internal/autoupdate"
	"github.com/Sparrived/auto-model-key-router/internal/selfupdate"
	"runtime"
	"strings"
	"testing"
)

func TestReleaseIdentity(t *testing.T) {
	d := strings.Repeat("ab", 32)
	asset := selfupdate.AssetName("8.1.2", runtime.GOOS, runtime.GOARCH)
	c := autoupdate.Candidate{Source: "native", Tag: "v8.1.2", AssetVersion: "8.1.2", OS: runtime.GOOS, Arch: runtime.GOARCH, Asset: asset, Digest: d}
	line := d + "  " + asset + "\n"
	if !valid(c, "8.1.1") || !manifestOK(line, c) {
		t.Fatal("合法发布身份没有通过")
	}
	if valid(c, "8.1.2") || manifestOK(line+line, c) || manifestOK(strings.Repeat("f", 64)+line[64:], c) {
		t.Fatal("不能降级、接受冲突清单或不一致的摘要")
	}
	c.Arch = "mismatch"
	if valid(c, "8.1.1") {
		t.Fatal("平台错配")
	}
}

func TestRestartNotEnough(t *testing.T) {
	for _, tc := range []struct {
		newOK, oldOK bool
		want         string
		restarts     int
	}{{true, false, "succeeded", 1}, {false, true, "rolled_back", 2}, {false, false, "rollback_failed", 2}} {
		calls := 0
		restored := false
		got := settle(func() bool { calls++; return true }, func(old bool) bool {
			if old {
				return tc.oldOK
			}
			return tc.newOK
		}, func() bool { restored = true; return true })
		if got != tc.want || calls != tc.restarts || restored == tc.newOK {
			t.Fatal(got, calls, restored)
		}
	}
}
