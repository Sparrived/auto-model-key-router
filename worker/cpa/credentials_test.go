package main

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestImportCredentialExclusive(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("auth", 0700); err != nil {
		t.Fatal(err)
	}
	const raw = `{"type":"claude","access_token":"fixture"}`
	for _, name := range []string{"../a.json", `x\a.json`, "NUL.json", "a..b.json", ".hidden.json"} {
		if importCredential(name, []byte(raw)) != 422 {
			t.Fatal("非法文件名未拒绝")
		}
	}
	for _, body := range []string{`{"type":"codex","access_token":"fixture","base_url":"https://invalid.test"}`, `{"type":"claude","access_token":"fixture","proxy_url":"http://invalid.test"}`, `{"type":"plugin","access_token":"fixture"}`, `{"type":"codex","access_token":"fixture","headers":{}}`} {
		if importCredential("a.json", []byte(body)) != 422 {
			t.Fatal("非白名单字段未拒绝")
		}
	}
	if importCredential("a.json", []byte(raw)) != 200 || importCredential("a.json", []byte(strings.Replace(raw, "fixture", "changed", 1))) != 409 {
		t.Fatal("独占写入失效")
	}
	got, err := os.ReadFile("auth/a.json")
	if err != nil || !strings.Contains(string(got), "fixture") {
		t.Fatal("覆盖了已有文件")
	}
}

func TestCredentialMiddlewareRejectsUnsafeRequests(t *testing.T) {
	old := credentialHost
	defer func() { credentialHost = old }()
	configureCredentials(startup{ManagementKey: "fixture"})
	g := gin.New()
	g.Use(managedRoutes)
	for _, tc := range []struct {
		method, path, query, key string
		want                     int
	}{
		{"POST", "/v8/management/credentials", "?name=x.json", "", 401},
		{"POST", "/v8/management/oauth/callback", "", "", 401},
		{"GET", "/v8/management/oauth/auth-url", "?provider=codex&is_webui=true", "fixture", 422},
		{"DELETE", "/v8/management/credentials", "?name=a.json&all=true", "fixture", 422},
	} {
		g.Handle(tc.method, tc.path, func(c *gin.Context) { c.Status(200) })
		r := httptest.NewRequest(tc.method, tc.path+tc.query, nil)
		r.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatal(tc.path, w.Code)
		}
	}
}
