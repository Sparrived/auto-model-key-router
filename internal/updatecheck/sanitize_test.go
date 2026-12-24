package updatecheck

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestSafeErrorTextStripsQueryUserinfoAndTokens(t *testing.T) {
	err := &url.Error{
		Op:  "Get",
		URL: "https://user:pass@release-assets.githubusercontent.com/obj?X-Amz-Signature=SuperSign&token=abc",
		Err: errors.New("read https://release-assets.githubusercontent.com/obj?sig=InnerSig failed: connection reset\nby peer; Authorization: Bearer sk-secret-token-value"),
	}
	got := SafeErrorText(err, 300)
	for _, leaked := range []string{"user:pass", "SuperSign", "token=abc", "InnerSig", "sk-secret-token-value"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("SafeErrorText 泄露敏感片段 %q: %s", leaked, got)
		}
	}
	if !strings.Contains(got, "connection reset by peer") {
		t.Fatalf("SafeErrorText 应保留底层原因: %s", got)
	}
	if long := SafeErrorText(errors.New(strings.Repeat("a", 500)), 50); len([]rune(long)) > 51 {
		t.Fatalf("未按 rune 截断长度: %d", len([]rune(long)))
	}
	if SafeErrorText(context.DeadlineExceeded, 100) != "context deadline exceeded" {
		t.Fatal("普通错误文本不应被改写")
	}
}
