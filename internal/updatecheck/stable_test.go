package updatecheck

import (
	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"testing"
	"time"
)

func TestRejectIndependentAndUnstable(t *testing.T) {
	for _, tag := range []string{"cpa-worker-v8.1.36", "v8.1.2-rc1", "v08.1.2", "v8.1.2/../x"} {
		r := CheckLatestRelease(func(string, map[string]string, time.Duration) (*canonical.Value, error) {
			return canonical.ParseString(`{"tag_name":"` + tag + `"}`)
		}, "8.1.1", time.Second)
		if r.UpdateAvailable() || r.Error == nil {
			t.Fatal(tag)
		}
	}
}
