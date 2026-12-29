package redact

import (
	"encoding/base64"
	"regexp"
	"strconv"
	"strings"
)

// 内置类别名。counts 与追踪事件的键都用这些名字，自定义规则统一记为 custom。
const (
	CategoryManaged    = "managed"
	CategoryAPIKey     = "api_key"
	CategoryToken      = "token"
	CategoryPassword   = "password"
	CategoryPrivateKey = "private_key"
	CategoryCustom     = "custom"
)

// 优先级：数值越小越优先，在命中区间重叠时决定合并后的归属类别。
// managed 永远排第一：它是配置里真实存在的密钥，不能被别的规则抢走。
const (
	prioManaged = iota
	prioCustom
	prioPrivateKey
	prioAPIKey
	prioToken
	prioPassword
)

// rule 是一条内置检测规则。
type rule struct {
	category string
	priority int
	re       *regexp.Regexp
	// group 是命中值所在的捕获组序号；0 表示整个匹配。
	// 内置规则只保留「值」本身，键名、Bearer、Basic 之类的上下文留在原文里。
	group int
	// 仅这些弱模式需要核对上下文，其余规则（含受管和自定义）从不放行。
	assignment bool
	scheme     bool
}

// unquotedValue 是无引号赋值的取值字符集：遇到空白、引号、分号、逗号、& 与
// 尖括号即停，因此不会把 URL 参数、JSON 片段和 {{AMKR_...}} 占位符吞进去。
const unquotedValue = `[^\s"',;&<>()\[\]{}]`

// 带引号的键可跨行排版；普通赋值不跨行吞掉下一项。
const assignmentSep = `(?:["']\s*[:=：]\s*|[ \t]*[:=：][ \t]*)`

// keyPrefix 让规则能命中 OPENAI_API_KEY、db-password 这类带前缀的键名：
// RE2 没有反向引用，只能把前缀显式写成一个可重复的分组。
const keyPrefix = `(?i)\b(?:[a-z0-9]+[_.\-]+)*(?:`

// 各类「键名 = 值」的名字集合。
const (
	apiKeyNames = `(?:management|worker)[_-]key|api[_-]?key|apikey|access[_-]?key(?:[_-]?id)?|secret[_-]?key|client[_-]?secret|app[_-]?secret|app[_-]?key|api[_-]?secret|account[_-]?key|shared[_-]?access[_-]?key`
	tokenNames  = `token|auth[_-]?token|access[_-]?token|refresh[_-]?token|id[_-]?token|session[_-]?token|private[_-]?token|secret[_-]?token|bearer[_-]?token|api[_-]?token|session[_-]?id|sessionid|sid|csrf[_-]?token|xsrf[_-]?token|csrf|xsrf|jwt|authorization|auth`
	passNames   = `password|passwd|pwd`
)

var fieldRules = []rule{
	{category: CategoryAPIKey, re: regexp.MustCompile(keyPrefix + apiKeyNames + `|secret)$`)},
	{category: CategoryToken, re: regexp.MustCompile(keyPrefix + tokenNames + `|cookie)$`)},
	{category: CategoryPassword, re: regexp.MustCompile(`(?:` + keyPrefix + passNames + `)|密码|口令)$`)},
}

// PTY 的编号是客户端再次操作终端所需的句柄，不是登录令牌。只跳过这条
// 字段名推断，值本身仍需经过受管密钥、自定义规则和 Cookie 等独立检测。
var ptyHandle = regexp.MustCompile(`^pty-[0-9]{1,19}$`)

func terminalHandle(key, value string) bool {
	return (strings.EqualFold(key, "sessionId") || strings.EqualFold(key, "session_id") ||
		strings.EqualFold(key, "session-id")) && ptyHandle.MatchString(value)
}

func (s *Scanner) fieldCategory(key, value string) string {
	if terminalHandle(key, value) {
		return ""
	}
	for _, r := range fieldRules {
		if s.categories[r.category] && r.re.MatchString(key) {
			return r.category
		}
	}
	return ""
}

// 带引号的值以同种、未转义的引号结尾。匹配原始字节，回填时保留 JSON/代码中的转义。
func assignRules(category string, priority int, prefix string, minLen int) []rule {
	n := strconv.Itoa(minLen)
	build := func(value string) rule {
		return rule{category: category, priority: priority, group: 1,
			re: regexp.MustCompile(prefix + value), assignment: true}
	}
	return []rule{
		build(`"((?:[^"\\\r\n]|\\[^\r\n]){` + n + `,})"`),
		build(`'((?:[^'\\\r\n]|\\[^\r\n]){` + n + `,})'`),
		build(`(` + unquotedValue + `{` + n + `,})`),
	}
}

// 这些判断只适用于弱语境。显式认证头、受管值、厂商前缀和自定义规则独立生效。
var (
	envReference   = regexp.MustCompile(`^(?:(?:process\.env|import\.meta\.env|os\.environ|env)\.[a-zA-Z_][a-zA-Z_0-9]*|\$[A-Z_][A-Z_0-9]*)$`)
	templateRef    = regexp.MustCompile(`^\$\{[a-zA-Z_][a-zA-Z_0-9]*\}$`)
	codeReference  = regexp.MustCompile(`^(?:req(?:uest)?|config|settings|form|response|data|user|this|self|body|credentials|params)(?:\.[A-Za-z_][a-zA-Z_0-9]*)+$`)
	identifier     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9.]*$`)
	schemeHeader   = regexp.MustCompile(`(?i)\bauthorization["']?[ \t]*[:=][ \t]*["']?[ \t]*$`)
	tokenCountLead = regexp.MustCompile(`(?i)(?:输入|输出|消耗|总计|\binput|\boutput|\btotal)[ \t]*$`)
	countWithUnit  = regexp.MustCompile(`(?i)^[0-9][0-9,._]*[ \t]*(?:个|次|tokens?\b|的?(?:费用|耗时|价格)|[，,][ \t]*(?:平均|费用|耗时|价格|cost\b|usage\b))`)
	numericCount   = regexp.MustCompile(`^[0-9][0-9,._]*(?:$|[，。；、])`)
	instruction    = regexp.MustCompile(`^(?:请[\p{Han}]|至少|不得少于|不能少于|不少于|建议|点击|打开|先输入|进入|找回|怎么|如何|应该|重置流程|通过邮箱|向[左右]转|可通过|根据提示|忘记了|修改后|输入框|必填项)`)
	chinesePrompt  = regexp.MustCompile(`^(?:请勿|请不要|请使用|请先|请点击|请输入)[\p{Han}]{4,}$`)
	pwdAction      = regexp.MustCompile(`(?:修改|找回|重置|设置|更换|忘记)(?:登录|开机|支付)?$`)
	maskedHint     = regexp.MustCompile(`^[*•]{3,}(?:$|[，。；（])`)
	englishHint    = regexp.MustCompile(`(?i)^(?:must |please |click |required[, ]|follow |should |enter |reset |select |authentication failed\b|optional field\b)`)
	nounBearer     = regexp.MustCompile(`(?i)\b(?:flag|standard|token|torch|ring|news)[ -]$`)
	destructure    = regexp.MustCompile(`\b(?:const|let|var)\s*\{[^{}]*$`)
	asyncCall      = regexp.MustCompile(`^[ \t]+[A-Za-z_$][A-Za-z0-9_$.]*\s*\(`)
	// 只有空参数、引用参数或类型下标才是明显的代码；不能因口令后有注解就放行。
	callSuffix     = regexp.MustCompile(`^\([ \t]*(?:["']|\))`)
	indexSuffix    = regexp.MustCompile(`^\[[ \t]*(?:["']|[a-zA-Z_][a-zA-Z_0-9.]*[ \t]*\])`)
	cookieTemplate = regexp.MustCompile(`^<[a-zA-Z_][a-zA-Z_0-9.-]*>$`)
)

// 没有 Authorization 头时，Basic/Bearer 也常作为普通英文单词使用。
func schemeProse(before, prefix, value string) bool {
	if schemeHeader.MatchString(before[max(0, len(before)-96):]) {
		return false
	}
	word := strings.TrimRight(value, ".")
	if len(word) >= 20 || strings.ContainsAny(word, "0123456789=+/_~") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(prefix), "basic") {
		// 纯字母也能编码用户名:密码，不能只按字符集排除。
		decoded, err := base64.RawStdEncoding.DecodeString(word)
		return err != nil || !strings.Contains(string(decoded), ":")
	}
	if strings.EqualFold(word, "authentication") || strings.EqualFold(word, "authorization") {
		return true
	}
	// 独立 Bearer 行仍按凭据处理；flag bearer 等明确的名词短语不是认证头。
	return nounBearer.MatchString(before[max(0, len(before)-40):])
}

func nonLiteral(before, prefix, value, after string) bool {
	if terminalHandle(strings.TrimRight(prefix, "\"' \t\r\n=:："), value) {
		return true
	}
	if templateRef.MatchString(value) || strings.Trim(value, "*•") == "" {
		return true
	}
	if strings.HasSuffix(prefix, `"`) || strings.HasSuffix(prefix, "'") {
		// 输入提示末尾的引号不是赋值起点，不能吞掉后面的代码直到下一个引号。
		return strings.HasPrefix(value, ")") && (strings.HasSuffix(before, "请输入") || strings.HasSuffix(before, `input("`) || strings.HasSuffix(before, "input('"))
	}
	sep := strings.TrimSpace(prefix)
	// 未加引号的比较表达式、类型标注、函数调用和配置取值不是口令。
	if strings.HasSuffix(sep, "=") && strings.HasPrefix(value, "=") {
		return true
	}
	if envReference.MatchString(value) || value == "$" || codeReference.MatchString(value) {
		return true
	}
	if identifier.MatchString(value) && (callSuffix.MatchString(after) || indexSuffix.MatchString(after)) {
		return true
	}
	if value == "await" && asyncCall.MatchString(after[:min(len(after), 128)]) {
		return true
	}
	key := strings.TrimSpace(strings.TrimRight(sep, "=:："))
	if strings.HasSuffix(key, `"`) || strings.HasSuffix(key, "'") {
		return false
	}
	if strings.HasSuffix(sep, "=") {
		return strings.EqualFold(key, "pwd") && (strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~/"))
	}
	if destructure.MatchString(before[max(0, len(before)-128):]) && identifier.MatchString(value) {
		return true
	}
	switch value {
	case "string", "String", "str", "number", "boolean":
		return true
	}
	if strings.EqualFold(key, "token") {
		// 用量统计中数字常常比令牌还长；只有明确的单位或用量标签才排除。
		if numericCount.MatchString(value) && tokenCountLead.MatchString(before[max(0, len(before)-48):]) {
			return true
		}
		if countWithUnit.MatchString(value[:min(len(value), 64)] + after[:min(len(after), 32)]) {
			return true
		}
		switch strings.ToLower(strings.TrimRight(value, ".,。，“”！？：；、")) {
		case "generation", "completion", "consumption", "estimation", "tokenization", "optimization", "definition", "counting":
			return true
		}
		return strings.HasPrefix(value, "识别") || strings.HasPrefix(value, "prompt、")
	}
	if key == "密码" || key == "口令" {
		// 提示句通常带有操作动词和句读；没有该上下文的短中文值仍需检测。
		if chinesePrompt.MatchString(value) || maskedHint.MatchString(value) {
			return true
		}
		sentence := strings.ContainsAny(value, "，。！？、；“”") || strings.HasPrefix(after, " ")
		return sentence && (instruction.MatchString(value) || strings.HasSuffix(before, "通关") || pwdAction.MatchString(before[max(0, len(before)-48):]) && (strings.HasPrefix(value, "使用") || strings.HasPrefix(value, "在")))
	}
	return strings.EqualFold(key, "password") && (maskedHint.MatchString(value) || englishHint.MatchString(value[:min(len(value), 64)]+after[:min(len(after), 40)]))
}

// builtinRules 是全部内置规则；启用哪些类别由策略决定。
var builtinRules = buildBuiltinRules()

func buildBuiltinRules() []rule {
	rules := []rule{
		// ---- 私钥块：整块（含 BEGIN/END 行）作为一个命中值 ----
		{category: CategoryPrivateKey, priority: prioPrivateKey,
			re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)},
		// 截断的私钥（没有 END 行）：从 BEGIN 行起吃掉后面的 base64 正文行。
		{category: CategoryPrivateKey, priority: prioPrivateKey,
			re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:(?:\r?\n|\\n)[A-Za-z0-9+/=]{4,})+`)},

		// ---- 带厂商前缀的密钥 ----
		{category: CategoryAPIKey, priority: prioAPIKey,
			re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`)},
		{category: CategoryAPIKey, priority: prioAPIKey,
			re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
		{category: CategoryAPIKey, priority: prioAPIKey,
			re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
		{category: CategoryAPIKey, priority: prioAPIKey,
			re: regexp.MustCompile(`\bxai-[A-Za-z0-9]{20,}`)},
		{category: CategoryAPIKey, priority: prioAPIKey,
			re: regexp.MustCompile(`\bgsk_[A-Za-z0-9]{20,}`)},
		{category: CategoryAPIKey, priority: prioAPIKey,
			re: regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`)},
		{category: CategoryToken, priority: prioToken,
			re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`)},
		{category: CategoryToken, priority: prioToken,
			re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`)},
		{category: CategoryToken, priority: prioToken,
			re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{16,}`)},
		{category: CategoryToken, priority: prioToken,
			re: regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`)},
		{category: CategoryToken, priority: prioToken,
			re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},

		// ---- 认证头：只替换凭据本身，保留方案名 ----
		{category: CategoryToken, priority: prioToken, group: 1, scheme: true,
			re: regexp.MustCompile(`(?i)\bbearer[ \t]+([A-Za-z0-9_.~+/-]{8,}=*)`)},
		{category: CategoryToken, priority: prioToken, group: 1, scheme: true,
			re: regexp.MustCompile(`(?i)\bbasic[ \t]+([A-Za-z0-9+/]{8,}={0,2})`)},
		{category: CategoryToken, priority: prioToken, group: 1,
			re: regexp.MustCompile(`(?i)\bauthorization\s*:\s*(?:token|apikey|api[_-]key)\s+([A-Za-z0-9_.~+/-]{8,}=*)`)},

		// ---- 连接串里的口令：只替换 user:pass@ 的 pass ----
		{category: CategoryPassword, priority: prioPassword, group: 1,
			re: regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/:@]*:([^\s/@"'<>{}]+)@`)},
	}

	name := func(names string) string { return keyPrefix + names + `)\b` + assignmentSep }
	rules = append(rules, assignRules(CategoryAPIKey, prioAPIKey, name(apiKeyNames), 8)...)
	rules = append(rules, assignRules(CategoryToken, prioToken, name(tokenNames), 7)...)
	// 密码字段语义明确，不能用最小长度排除短密码。
	rules = append(rules, assignRules(CategoryPassword, prioPassword, name(passNames), 1)...)
	rules = append(rules, assignRules(CategoryPassword, prioPassword, `(?:密码|口令)`+assignmentSep, 1)...)
	// 裸 secret 只认等号：避免把「secret: 某段说明文字」整段当成凭据。
	rules = append(rules, assignRules(CategoryAPIKey, prioAPIKey, keyPrefix+`secret)\b["']?[ \t]*=[ \t]*`, 8)...)
	return rules
}

// 只找请求头起点。值可能位于命令行、JSON 或普通头行中，不能贪婪地吞掉后续参数。
var cookieHeaderRe = regexp.MustCompile(`(?i)\b(set-)?cookie(?:["']\s*:\s*|[ \t]*:[ \t]*)`)

// cookieAttributes 是不含凭据的 Cookie 属性名，命中的值不替换。
var cookieAttributes = map[string]struct{}{
	"path": {}, "domain": {}, "expires": {}, "max-age": {}, "samesite": {},
	"version": {}, "comment": {}, "priority": {}, "partitioned": {},
}

// dataURIRe 定位内嵌的 data URI；这些区间属于多媒体内容，命中值一律不动。
var dataURIRe = regexp.MustCompile(`data:[A-Za-z0-9.+/-]+;base64,[A-Za-z0-9+/=_-]+`)

// docPlaceholders 是文档与模板里常见的假值：命中它们不算凭据。
// 只对内置与自定义规则生效，managed（配置里的真实密钥）不查这张表。
var docPlaceholders = map[string]struct{}{
	"null": {}, "none": {}, "undefined": {}, "changeme": {}, "example": {},
	"todo": {}, "notset": {}, "not_set": {}, "empty": {},
	"your_api_key": {}, "your-api-key": {}, "yourapikey": {}, "your_api_key_here": {},
	"your_token": {}, "your-token": {}, "your_token_here": {},
}

// isDocPlaceholder 报告值是否是文档占位假值。
func isDocPlaceholder(value string) bool {
	_, ok := docPlaceholders[strings.ToLower(value)]
	return ok
}
