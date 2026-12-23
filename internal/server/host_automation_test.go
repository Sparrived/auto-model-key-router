package server

import (
	"fmt"
	"github.com/Sparrived/auto-model-key-router/internal/selfupdate"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

func TestHostStableCandidate(t *testing.T) {
	a := newSelfUpdateApp(t, nil)
	a.options.Version = "8.1.1"
	for _, tc := range []struct {
		tag       string
		valid     bool
		available bool
	}{{"cpa-worker-v8.1.36", false, false}, {"v8.1.1", true, false}, {"v8.1.2", true, true}, {"v8.2.0", true, false}, {"v8.1.2-rc.1", false, false}} {
		transport := testRound(func(r *http.Request) (*http.Response, error) {
			asset := selfupdate.AssetName(strings.TrimPrefix(tc.tag, "v"), runtime.GOOS, runtime.GOARCH)
			payload := fmt.Sprintf(`{"tag_name":%q,"published_at":"2026-12-22T10:00:00Z","assets":[{"name":%q,"state":"uploaded","size":4000,"digest":"sha256:%s"},{"name":"checksums.txt","state":"uploaded","size":100,"digest":"sha256:%s"}]}`, tc.tag, asset, strings.Repeat("a", 64), strings.Repeat("b", 64))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header)}, nil
		})
		got, _, err := a.checkHost(t.Context(), transport)
		if (err == nil) != tc.valid || (got.Tag != "") != tc.available {
			t.Fatalf("%s: %+v %v", tc.tag, got, err)
		}
	}
}
