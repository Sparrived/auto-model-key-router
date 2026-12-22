package api

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCodexPassiveWindowDuration(t *testing.T) {
	for _, tc := range []struct {
		minutes int
		label   string
	}{{300, "5 小时"}, {1440, "24 小时"}, {10080, "7 天"}, {0, "主要窗口"}} {
		signals := map[string]any{
			"X-Codex-Primary-Used-Percent":     "42",
			"X-Codex-Secondary-Window-Minutes": float64(0),
			"X-Codex-Secondary-Used-Percent":   "0",
		}
		if tc.minutes > 0 {
			signals["X-Codex-Primary-Window-Minutes"] = float64(tc.minutes)
		}
		got := passiveQuotaWindows("codex", signals)
		if len(got) != 1 || got[0].Key != "codex/primary" || got[0].Window != "primary" || got[0].WindowMinutes != tc.minutes || got[0].Label != tc.label {
			t.Fatalf("时长 %d 的窗口身份错误: %+v", tc.minutes, got)
		}
		raw, err := json.Marshal(got)
		if err != nil || strings.Contains(string(raw), `"window_minutes":`) != (tc.minutes > 0) {
			t.Fatalf("时长字段序列化错误: %s, %v", raw, err)
		}
	}
}
