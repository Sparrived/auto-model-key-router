package mediaadapter

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// 错误发生阶段，用于下游错误码、request_media 旁挂表与结构化日志。
const (
	StageClientValidation  = "client_validation"
	StageCapability        = "capability_check"
	StageUpstream          = "upstream"
	StageUpstreamAuth      = "upstream_auth"
	StageUpstreamRateLimit = "upstream_rate_limit"
	StageUpstreamGenerate  = "upstream_generation"
	StageMediaParse        = "media_parse"
	StageMediaDownload     = "media_download"
	StageResponseFormat    = "response_format"
	StageCanceled          = "canceled"
	StageTaskTimeout       = "task_timeout"
	StageQueue             = "queue"
	StageTask              = "task"
	StageInterrupted       = "interrupted"
	StageConfig            = "config"
)

// Error 是媒体适配链路的结构化错误。
//
// Message 必须是已经脱敏、可直接回给下游的说明：不得包含 Base64 正文、Cookie、
// Authorization、API Key 或带签名 query 的完整 URL。构造时请经过 SanitizeMessage
// 或只拼接静态文案与状态码。
type Error struct {
	Status         int
	Code           string
	Stage          string
	Message        string
	UpstreamStatus int
	SentUpstream   bool
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// NewError 构造一个已脱敏的适配错误。
func NewError(status int, code, stage, format string, args ...any) *Error {
	return &Error{
		Status:  status,
		Code:    code,
		Stage:   stage,
		Message: SanitizeMessage(fmt.Sprintf(format, args...)),
	}
}

// AsError 把任意 error 折算成 *Error；未知错误不直接回显原文，避免泄露 URL 或响应正文。
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var ae *Error
	if errors.As(err, &ae) && ae != nil {
		return ae
	}
	return &Error{Status: 502, Code: "media_adapter_error", Stage: StageUpstream, Message: "媒体协议转换失败"}
}

var (
	kvSecretRe = regexp.MustCompile(`(?i)\b(sig|signature|token|api_key|access_token|cookie|authorization)=([^\s&,;]+)`)
	urlQueryRe = regexp.MustCompile(`(https?://[^\s"'\])<>?]+)\?[^\s"'\])<>]*`)
	bearerRe   = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	longB64Re  = regexp.MustCompile(`[A-Za-z0-9+/]{160,}={0,2}`)
)

// SanitizeMessage 清理错误说明里的签名 query、Bearer 凭据和长 Base64 串，并限制长度。
func SanitizeMessage(text string) string {
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, text)
	text = urlQueryRe.ReplaceAllString(text, "$1?<redacted>")
	text = kvSecretRe.ReplaceAllString(text, "$1=<redacted>")
	text = bearerRe.ReplaceAllString(text, "Bearer <redacted>")
	text = longB64Re.ReplaceAllString(text, "<redacted-base64>")
	text = strings.TrimSpace(text)
	const maxRunes = 500
	runes := []rune(text)
	if len(runes) > maxRunes {
		text = string(runes[:maxRunes]) + "…"
	}
	return text
}
