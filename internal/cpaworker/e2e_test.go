package cpaworker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 独立演练：使用临时 vendor 模块让 Go 链接器写入可由 debug/buildinfo
// 读取的依赖版本。无需安装 SDK、下载发布包或创建真实账号。
func TestWorkerReleaseDrill(t *testing.T) {
	if os.Getenv("AMKR_UPDATE_DRILL") != "1" {
		t.Skip("AMKR_UPDATE_DRILL=1 enables the isolated binary build")
	}
	build := fixtureBuilder(t)
	runWorkerReleaseDrill(t, build)
}

func fixtureBuilder(t *testing.T) func(string, bool) string {
	dir := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		path = filepath.Join(dir, path)
		if os.MkdirAll(filepath.Dir(path), 0700) != nil || os.WriteFile(path, []byte(body), 0600) != nil {
			t.Fatal(path)
		}
	}
	write("main.go", `package main
import("os";"encoding/json";"bufio";"crypto/hmac";"crypto/sha256";"encoding/hex";"net/http";"io";"strconv";"path/filepath"; sdk "github.com/router-for-me/CLIProxyAPI/v8")
func main(){var boot struct{Proof string `+"`json:\"proof_key\"`"+`;Port int;Version int;Management string `+"`json:\"management_key\"`"+`};in:=bufio.NewReader(os.Stdin);line,_:=in.ReadBytes('\n');if json.Unmarshal(line,&boot)!=nil||boot.Version!=1{os.Exit(2)};if sdk.Fail&&filepath.Base(os.Getenv("HOME"))=="second"{os.Exit(3)};go func(){io.Copy(io.Discard,in);os.Exit(0)}();http.ListenAndServe("127.0.0.1:"+strconv.Itoa(boot.Port),http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){if challenge:=r.Header.Get("X-AMKR-Challenge");challenge!=""{h:=hmac.New(sha256.New,[]byte(boot.Proof));h.Write([]byte(challenge));w.Header().Set("X-AMKR-Proof",hex.EncodeToString(h.Sum(nil)));w.WriteHeader(204);return};if r.URL.Path!="/v8/management/credentials"||r.Header.Get("Authorization")!="Bearer "+boot.Management{w.WriteHeader(403);return};io.WriteString(w,"{}") }))}`)
	return func(v string, bad bool) string {
		write("go.mod", "module "+workerModule+"\n\ngo 1.24.2\nrequire "+sdkModule+" v"+v+"\n")
		write("vendor/modules.txt", "# "+sdkModule+" v"+v+"\n## explicit; go 1.24.2\n"+sdkModule+"\n")
		write("vendor/"+sdkModule+"/mock.go", fmt.Sprintf("package mock\nconst Fail=%t\n", bad))
		cmd := exec.Command("go", "build", "-buildvcs=false", "-mod=vendor", "-o", "fake.exe", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "fake.exe"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func runWorkerReleaseDrill(t *testing.T, build func(string, bool) string) {
	dir := t.TempDir()
	m, first := setup(t)
	_, second := setup(t)
	_, third := setup(t)
	first.ID = "first"
	second.ID = "second"
	third.ID = "third"
	m.binary = filepath.Join(dir, "worker.exe")
	m.stablePeriod = 300 * time.Millisecond
	if err := os.WriteFile(m.binary, []byte(build("8.1.35", false)), 0700); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []Spec{first, second, third} {
		if err := m.Start(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if m.Stop(t.Context(), third.ID) != nil {
		t.Fatal("stop")
	}
	for _, v := range []string{"8.1.36", "8.1.37"} {
		bad := v == "8.1.37"
		b := build(v, bad)
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(b)))
		payload := strings.Replace(publishedWorker(v), fmt.Sprintf("%x", sha256.Sum256([]byte(v))), digest, 1)
		tr := discoveryHTTP(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "api.github.com" {
				return discoveryReply(200, "["+payload+"]"), nil
			}
			if !strings.HasSuffix(r.URL.Path, "/cpa-worker-v"+v+"/"+componentName(v)) {
				t.Fatal(r.URL.Path)
			}
			return discoveryReply(200, b), nil
		})
		current, e := m.CurrentCandidate()
		if e != nil {
			t.Fatal(e)
		}
		candidate, e := Discover(t.Context(), tr, current, "patch")
		if e != nil {
			t.Fatal(e)
		}
		old, e := m.inspectComponent()
		if e != nil {
			t.Fatal(e)
		}
		e = m.apply(t.Context(), "install", old, candidate, func(context.Context) (func(), error) { return func() {}, nil }, tr)
		if bad && (!errors.Is(e, ErrUpdateRolledBack) || !m.IsQuarantined(candidate)) || !bad && e != nil {
			t.Fatal(e)
		}
		after, err := m.CurrentCandidate()
		if err != nil || after.SDKVersion != "8.1.36" {
			t.Fatal(err, after)
		}
		assertGroup(t, m, after.Digest)
		t.Logf("SDK %s -> %s; running=2 stopped=1 actual=%s result=%v", current.SDKVersion, v, after.SDKVersion, e)
	}
}
