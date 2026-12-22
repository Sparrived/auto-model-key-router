package quota

import "testing"

func TestUsageIDs(t *testing.T) {
	a, c := UsageIDs("https://api.commandcode.ai/provider", "k")
	b, d := UsageIDs("https://API.COMMANDCODE.AI/v1/", "k")
	if a == b || c != d || c == "" {
		t.Fatal("实例保留路径，Command Code 凭据跨路径归集")
	}
	_, goID := UsageIDs("https://opencode.ai/zen/go/v1", "k")
	_, zen := UsageIDs("https://opencode.ai/zen/v1", "k")
	_, other := UsageIDs("https://opencode.ai/zen/go/v1", "other")
	if goID == zen || goID == other {
		t.Fatal("不能混算预付费或其他凭据")
	}
}
