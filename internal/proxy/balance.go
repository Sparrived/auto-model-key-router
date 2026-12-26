package proxy

import (
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/keypool"
)

// balanceReason 给限流日志凑一句「凭什么判它欠费」。
//
// 两种来路分别交代：
//   - 正文命中了信号（`insufficient_quota`、`余额不足`……）：信号本身就是最准的理由，
//     直接用它——它是判定表里的成员，读日志的人可以拿它去对照那张表；
//   - 只能靠 402 判定（正文里没有可识别的信号：网关错误页、HTML、空体）：附上原文摘要。
//     这是最可能误伤的一类判定（上游把 402 用作别的「需要付款」语义时正文才有线索），
//     所以宁可多带一句原文；正文确实为空时退回状态码本身。
//
// 先返回完整摘要供上层清洗，再压缩和截断，避免落盘半截密钥。
func balanceReason(statusCode int, content []byte) string {
	if signal := keypool.BalanceBodySignal(content); signal != "" {
		return signal
	}
	// 与非 200 日志使用同一层解码后的消息，避免 JSON 转义掩盖 Cookie、带引号的密码等。
	if strings.TrimSpace(string(content)) != "" {
		excerpt := upstreamReasonText(content)
		return strconv.Itoa(statusCode) + "：" + excerpt
	}
	return strconv.Itoa(statusCode)
}
