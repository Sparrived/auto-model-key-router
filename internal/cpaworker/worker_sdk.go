package cpaworker

import (
	"debug/buildinfo"
	"errors"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	workerModule = "github.com/Sparrived/auto-model-key-router/worker/cpa"
	sdkModule    = "github.com/router-for-me/CLIProxyAPI/v8"
)

var (
	ErrUnknownSDK      = errors.New("无法确认本地 Worker SDK 版本，请人工核实后手动安装")
	ErrReleaseConflict = errors.New("Worker 发布信息、SHA-256 或 SDK 版本缺失或冲突，请人工核实")
	ErrNoPlatform      = errors.New("当前平台和启动协议没有适配的 Worker 资产")
	ErrNoCandidate     = errors.New("没有符合策略的新版 Worker")
)

func ValidSDK(v string) bool { return stableVersion.MatchString(v) && strings.HasPrefix(v, "8.") }

// CompareSDK 的输入必须先过 ValidSDK；不接受预发布、构建后缀或模糊版本。
func CompareSDK(a, b string) int {
	if !stableVersion.MatchString(a) || !stableVersion.MatchString(b) {
		return 0
	}
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := range left {
		x, _ := strconv.Atoi(left[i])
		y, _ := strconv.Atoi(right[i])
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}

// 读取编译信息不启动程序，不信任路径、资产名、AMKR 的版本或自定义替代模块。
func workerSDK(info *debug.BuildInfo, official bool) string {
	if info == nil || info.Path != workerModule || info.Main.Path != workerModule || info.Main.Replace != nil {
		return ""
	}
	var osOK, archOK bool
	for _, s := range info.Settings {
		switch s.Key {
		case "GOOS":
			osOK = s.Value == runtime.GOOS
		case "GOARCH":
			archOK = s.Value == runtime.GOARCH
		case "vcs.modified":
			// 官方打包过程中产生未跟踪文件可能导致 dirty；只有已验官方摘要才可放行此标志。
			if !official && s.Value != "false" {
				return ""
			}
		}
	}
	if !osOK || !archOK {
		return ""
	}
	var version string
	for _, m := range info.Deps {
		if m == nil || m.Path != sdkModule {
			continue
		}
		if m.Replace != nil || version != "" || !strings.HasPrefix(m.Version, "v") || !ValidSDK(m.Version[1:]) {
			return ""
		}
		version = m.Version[1:]
	}
	return version
}

func LocalCandidate(binary string, saved Candidate) (Candidate, error) {
	digest, err := localDigest(binary)
	if err != nil || digest == "" {
		return Candidate{}, err
	}
	local := Candidate{Digest: digest}
	if saved.Digest == digest {
		if saved.Source == "" && saved.Tag == "" {
			if stableVersion.MatchString(saved.Version) {
				local.Version = saved.Version
				local.AssetVersion = saved.Version
			}
		} else if saved.validRelease() {
			local = saved
		} else {
			return local, ErrReleaseConflict
		}
	}
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		return local, nil
	}
	sdk := workerSDK(info, local.Source != "")
	if local.SDKVersion != "" && sdk != local.SDKVersion {
		return Candidate{Digest: digest}, ErrReleaseConflict
	}
	local.SDKVersion = sdk
	return local, nil
}

// 独立包在授予执行权限前必须证明其 SDK 与 tag 一致。随附包按 AMKR 版本分发，
// 不可将该版本推断成 SDK；两个来源都必须在授予执行权限前核实 Go 模块与平台。
func StagedCandidate(path string, v Candidate) (Candidate, error) {
	if !v.validRelease() {
		return Candidate{}, ErrReleaseConflict
	}
	digest, err := localDigest(path)
	if err != nil || digest != v.Digest {
		return Candidate{}, ErrReleaseConflict
	}
	info, _ := buildinfo.ReadFile(path)
	version := workerSDK(info, true)
	if version == "" || v.SDKVersion != "" && v.SDKVersion != version {
		return Candidate{}, ErrReleaseConflict
	}
	v.SDKVersion = version
	return v, nil
}
