// Package redact 提供出站请求的凭据脱敏扫描。
//
// 扫描器只负责「发现并替换」：命中值一律换成占位符，是否把原文发给上游由代理
// 按动作（mask / warn / block / route）决定。扫描器只处理当前请求；可由代理提供
// 限于同一已授权会话的历史快照，本包不维护跨请求明文表。
//
// 只改文本载体（消息正文、系统指令、输入、工具结果与工具参数），协议控制字段、
// 工具定义、签名块与多媒体一律不动；无法安全处理时返回不含原文的错误。
//
// Scanner 不是并发安全的：一次请求一个实例。
package redact

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
)

// 占位符格式固定为 {{AMKR_ + 32 位小写十六进制 + }}，总长 41，与 internal/restore 一致。
const (
	placeholderPrefix = "{{AMKR_"
	placeholderHexLen = 32
	maxMatches        = 4096
)

// 错误信息一律不含请求原文，调用方可以放心写进日志。
var (
	errNilScanner    = errors.New("redact: 扫描器未初始化")
	errTooMany       = errors.New("凭据匹配结果超出安全上限")
	errNilPayload    = errors.New("redact: 请求体为空，无法安全处理")
	errRootNotObject = errors.New("redact: 请求体不是 JSON 对象，无法安全处理")
)

// span 是文本里的半开区间。
type span struct{ start, end int }

// match 是一次命中：区间、类别与命中值。
type match struct {
	start, end int
	category   string
	priority   int
	value      string
}

// compiled 仅保存不可变匹配规则；同一代并发请求可以共享，不能放进程级缓存。
type compiled struct {
	key []byte // 本机或进程随机 HMAC 密钥
	// rules 是启用的内置规则加自定义规则；managed 单独编译成一条字面量交替。
	rules      []rule
	managed    *regexp.Regexp
	categories map[string]bool
	exceptions map[string]struct{}
}

// Scanner 是单个请求的脱敏扫描器。
type Scanner struct {
	*compiled
	scope  string
	err    error
	counts map[string]int
	total  int
	// mapping 是占位符 => 原值，byValue 是它的反向索引，用于同一请求内稳定去重。
	mapping     map[string]string
	byValue     map[string]string
	history     map[string]string
	known       map[string][]knownValue
	replayBytes int
}

// 预览、日志及无法使用持久密钥的部署共享进程随机密钥。
var (
	keyOnce sync.Once
	procKey []byte
	keyErr  error
)

func processKey() ([]byte, error) {
	keyOnce.Do(func() {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			keyErr = fmt.Errorf("redact: 生成进程密钥失败: %w", err)
			return
		}
		procKey = buf
	})
	return procKey, keyErr
}

// Factory 延迟到本代第一次扫描时才编译规则。每次调用都分配独立的映射和计数。
type Factory func(scope string) (*Scanner, error)

func NewFactory(cfg *config.RouterConfig, policy config.CredentialRedactionConfig) Factory {
	return NewKeyedFactory(cfg, policy, nil)
}

// NewKeyedFactory 只注入占位符生成密钥，不共享任何请求内容或还原映射。
func NewKeyedFactory(cfg *config.RouterConfig, policy config.CredentialRedactionConfig, key func() *[sha256.Size]byte) Factory {
	load := sync.OnceValues(func() (*compiled, error) {
		var seed *[sha256.Size]byte
		if key != nil {
			seed = key()
		}
		return compile(cfg, policy, seed)
	})
	return func(scope string) (*Scanner, error) {
		rules, err := load()
		if err != nil {
			return nil, err
		}
		return &Scanner{compiled: rules, scope: scope, counts: map[string]int{},
			mapping: map[string]string{}, byValue: map[string]string{}}, nil
	}
}

// New 供一次性预览使用；草稿规则不得污染生效的配置。
func New(cfg *config.RouterConfig, policy config.CredentialRedactionConfig, scope string) (*Scanner, error) {
	return NewFactory(cfg, policy)(scope)
}

func compile(cfg *config.RouterConfig, policy config.CredentialRedactionConfig, seed *[sha256.Size]byte) (*compiled, error) {
	var key []byte
	if seed != nil {
		key = seed[:]
	} else {
		var err error
		key, err = processKey()
		if err != nil {
			return nil, err
		}
	}
	cats, err := categorySet(policy.Categories)
	if err != nil {
		return nil, err
	}
	s := &compiled{
		key:        key,
		categories: cats,
		exceptions: make(map[string]struct{}, len(policy.Exceptions)),
	}
	for _, v := range policy.Exceptions {
		if v != "" {
			s.exceptions[v] = struct{}{}
		}
	}
	for _, r := range builtinRules {
		if cats[r.category] {
			s.rules = append(s.rules, r)
		}
	}
	for i, cr := range policy.Rules {
		re, err := regexp.Compile(cr.Pattern)
		if err != nil || re.MatchString("") {
			return nil, fmt.Errorf("redact: 自定义规则 #%d 无效", i)
		}
		s.rules = append(s.rules, rule{category: CategoryCustom, priority: prioCustom, re: re})
	}
	if cats[CategoryManaged] {
		if s.managed, err = managedRegexp(cfg); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// categorySet 把策略里的类别名解析成集合；空列表按全集处理。
func categorySet(names []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(names) == 0 {
		for _, c := range config.RedactionBuiltinCategories {
			out[c] = true
		}
		return out, nil
	}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		switch name {
		case CategoryManaged, CategoryAPIKey, CategoryToken, CategoryPassword, CategoryPrivateKey:
			out[name] = true
		default:
			return nil, fmt.Errorf("redact: 未知内置类别 %q", name)
		}
	}
	return out, nil
}

// managedRegexp 把配置里的真实密钥拼成一条字面量交替（长的在前，同起点取最长）。
func managedRegexp(cfg *config.RouterConfig) (*regexp.Regexp, error) {
	if cfg == nil {
		return nil, nil
	}
	seen := map[string]struct{}{}
	var keys []string
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		keys = append(keys, v)
	}
	for _, p := range cfg.Providers {
		for _, k := range p.Keys {
			add(k.APIKey)
		}
	}
	for _, m := range cfg.Models {
		for _, k := range m.Keys {
			add(k.APIKey)
		}
	}
	for _, a := range cfg.AccessKeys {
		add(a.Key)
	}
	for _, w := range cfg.Workspaces {
		add(w.APIKey)
		add(w.InferenceKey)
	}
	add(cfg.LocalAPIKey)
	if len(keys) == 0 {
		return nil, nil
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = regexp.QuoteMeta(k)
	}
	re, err := regexp.Compile(strings.Join(parts, "|"))
	if err != nil {
		return nil, errors.New("redact: 已管理密钥无法编译")
	}
	return re, nil
}

// Text 返回把命中值全部替换成占位符后的文本，同时累计 counts 与 mapping。
//
// 预览与日志都用它：结果永远是替换后的文本，原文只留在 mapping 里，由调用方决定
// 怎么用。是否启用（Enabled）与动作（Action）都不影响扫描器，它始终替换。
func (s *Scanner) Text(text string) string {
	if s == nil || text == "" {
		return text
	}
	return s.scan(text)
}

// Apply 原地改写请求体：把文本载体里的命中值换成占位符。
//
// 始终替换，是否发送原文由代理按动作决定。出错时请求体可能已被部分改写，调用方
// 必须丢弃整份请求体，不要继续发送。
func (s *Scanner) Apply(payload *canonical.Value) error {
	if s == nil {
		return errNilScanner
	}
	if payload == nil {
		return errNilPayload
	}
	if !payload.IsObject() {
		return errRootNotObject
	}
	s.applyRoot(payload)
	return s.err
}

// WithHistory 接收本次授权会话的只读快照。只把实际出现在当前文本载体里的
// 旧占位符加入返回映射；不能由模型在输出中自行指定其他历史值。
func (s *Scanner) WithHistory(values map[string]string) {
	s.history = values
}

// Counts 返回按类别统计的命中次数（每次替换记一次），返回副本。
func (s *Scanner) Counts() map[string]int {
	out := make(map[string]int, len(s.counts))
	for k, v := range s.counts {
		out[k] = v
	}
	return out
}

// Mapping 返回占位符 => 原值的对应关系（副本）。始终非 nil；只属于当前请求。
func (s *Scanner) Mapping() map[string]string {
	out := make(map[string]string, len(s.mapping))
	for k, v := range s.mapping {
		out[k] = v
	}
	return out
}

// 先合并相交区间，再进行单次替换。拼接检测与普通文本遵循相同的优先级。
func mergeMatches(ms []match) []match {
	sort.Slice(ms, func(i, j int) bool { return ms[i].start < ms[j].start })
	merged := ms[:0]
	for _, m := range ms {
		if n := len(merged); n > 0 && m.start < merged[n-1].end {
			prev := &merged[n-1]
			prev.end = max(prev.end, m.end)
			if m.priority < prev.priority {
				prev.priority, prev.category = m.priority, m.category
			}
			continue
		}
		merged = append(merged, m)
	}
	return merged
}

// 同一请求中，前文按字段名识别的凭据，可能在后续助手回复或工具参数中只剩值。
// 按前 8 字节索引；更短的值只匹配整个字段，避免把一位口令扩散到普通数字。
const replayPrefix = 8

type knownValue struct {
	value, category string
}

func (s *Scanner) remember(value, category string) {
	if value == "" || category == CategoryManaged || strings.HasPrefix(value, placeholderPrefix) {
		return
	}
	if s.known == nil {
		s.known = make(map[string][]knownValue)
	}
	key := value[:min(len(value), replayPrefix)]
	s.known[key] = append(s.known[key], knownValue{value, category})
}

func (s *Scanner) appendKnown(dst []match, text string) []match {
	if len(s.known) == 0 && len(s.history) == 0 {
		return dst
	}
	const size = len(placeholderPrefix) + placeholderHexLen + 2
	width := min(len(text), replayPrefix)
	limit := len(dst) + maxMatches
	for i := 0; i+width <= len(text); i++ {
		// 只有当前请求实际引用了旧占位符，才能回填，并从此处开始复用原值。
		// 不预先装载会话的所有值，否则既会改变前缀，也会放大模型的回填权限。
		if len(text)-i >= size && strings.HasPrefix(text[i:], placeholderPrefix) {
			tag := text[i : i+size]
			if value, ok := s.history[tag]; ok {
				s.mapping[tag] = value
				if _, seen := s.byValue[value]; !seen {
					s.byValue[value] = tag
					s.remember(value, CategoryToken)
				}
			}
			if _, ok := s.mapping[tag]; ok {
				i += size - 1
				continue
			}
		}
		var longest knownValue
		for _, v := range s.known[text[i:i+width]] {
			if len(v.value) <= len(longest.value) || len(v.value) > len(text)-i {
				continue
			}
			// 对大量相同前缀设置请求级比较上限，不能退化为无界的逐值全量扫描。
			s.replayBytes += len(v.value)
			if s.replayBytes > 128<<20 {
				s.err = errTooMany
				return nil
			}
			if strings.HasPrefix(text[i:], v.value) {
				longest = v
			}
		}
		if longest.value != "" {
			dst = append(dst, match{start: i, end: i + len(longest.value), category: longest.category, priority: prioPassword + 1, value: longest.value})
			if len(dst) > limit {
				s.err = errTooMany
				return nil
			}
		}
	}
	return dst
}

// 返回已通过例外和媒体过滤的原始区间，不在匹配时写入计数或还原表。
func (s *Scanner) matches(text string, replay bool) []match {
	if s.err != nil || text == "" {
		return nil
	}
	var ms []match
	if s.managed != nil {
		ms = s.appendRuleMatches(ms, rule{re: s.managed, category: CategoryManaged, priority: prioManaged}, text)
	}
	for i := range s.rules {
		if s.err != nil {
			return nil
		}
		ms = s.appendRuleMatches(ms, s.rules[i], text)
	}
	if s.err != nil {
		return nil
	}
	if s.categories[CategoryToken] {
		ms = s.appendCookieMatches(ms, text)
	}
	if len(ms) > maxMatches {
		s.err = errTooMany
		return nil
	}
	if replay {
		ms = s.appendKnown(ms, text)
	}
	if len(ms) == 0 {
		return nil
	}
	var protected []span
	if strings.Contains(text, "data:") {
		protected = dataURISpans(text)
	}
	if len(protected) > 0 {
		sort.Slice(ms, func(i, j int) bool { return ms[i].start < ms[j].start })
	}
	kept := ms[:0]
	pi := 0
	for _, m := range ms {
		for pi < len(protected) && protected[pi].end <= m.start {
			pi++
		}
		if m.category != CategoryManaged && (s.exempt(m.value) || (pi < len(protected) && m.start >= protected[pi].start && m.end <= protected[pi].end)) {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

func (s *Scanner) mask(text string, m match, lookalike bool) string {
	if s.total >= maxMatches {
		s.err = errTooMany
		return ""
	}
	s.total++
	s.counts[m.category]++
	return s.placeholder(text[m.start:m.end], text, lookalike, m.category)
}

func (s *Scanner) scan(text string) string {
	merged := mergeMatches(s.matches(text, true))
	if s.err != nil {
		return ""
	}
	if len(merged) == 0 {
		return text
	}
	lookalike := strings.Contains(text, placeholderPrefix)
	var b strings.Builder
	last := 0
	for _, m := range merged {
		b.WriteString(text[last:m.start])
		b.WriteString(s.mask(text, m, lookalike))
		last = m.end
	}
	b.WriteString(text[last:])
	return b.String()
}

// 同一正文的相邻文本块可能把密钥截在任意位置。拼接检测之外保留单块命中，
// 避免拼接后词界消失，例如前一块以字母结尾、下一块从 password= 开始。
func (s *Scanner) scanRun(fields []*canonical.Value) {
	if len(fields) == 0 || s.err != nil {
		return
	}
	if len(fields) == 1 {
		s.replaceString(fields[0])
		return
	}
	var joined strings.Builder
	var hits []match
	for _, field := range fields {
		// 旧值只在拼接后按文本顺序识别一次，后段的引用不能影响前段。
		for _, m := range s.matches(field.Str, false) {
			m.start += joined.Len()
			m.end += joined.Len()
			hits = append(hits, m)
		}
		if len(hits) > maxMatches {
			s.err = errTooMany
			return
		}
		joined.WriteString(field.Str)
	}
	text := joined.String()
	hits = append(hits, s.matches(text, true)...)
	if s.err != nil || len(hits) == 0 {
		return
	}
	hits = mergeMatches(hits)
	// 保持每个块及其元数据不动，跨块匹配的占位符只写入起点所在块。
	offset, consumed := 0, 0
	lookalike := strings.Contains(text, placeholderPrefix)
	for _, field := range fields {
		end := offset + len(field.Str)
		var b strings.Builder
		for len(hits) > 0 && hits[0].start < end {
			m := hits[0]
			b.WriteString(text[max(offset, consumed):m.start])
			b.WriteString(s.mask(text, m, lookalike))
			consumed = m.end
			hits = hits[1:]
		}
		if consumed > offset || b.Len() > 0 {
			if consumed < end {
				b.WriteString(text[max(consumed, offset):end])
			}
			field.Str = b.String()
		}
		offset = end
	}
}

// Err 供纯文本预览和日志路径检查，不能把超限后的空结果当作未命中。
func (s *Scanner) Err() error { return s.err }

// exempt 报告命中值是否被例外或文档假值放行。managed 不查：真实密钥不允许豁免。
func (s *Scanner) exempt(value string) bool {
	if _, known := s.mapping[value]; known {
		return true
	}
	if _, known := s.history[value]; known {
		return true
	}
	if _, ok := s.exceptions[value]; ok {
		return true
	}
	return isDocPlaceholder(value)
}

// 占位 Key（如 test、1）可能出现在英文单词或日期内部。只对不到 8 字节的
// 纯 ASCII 单词值要求词界；中文相邻、独立粘贴及带标点的密钥仍可精确命中。
func insideWord(text string, start, end int) bool {
	if end-start >= 8 {
		return false
	}
	isWord := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	for i := start; i < end; i++ {
		if !isWord(text[i]) {
			return false
		}
	}
	return start > 0 && isWord(text[start-1]) || end < len(text) && isWord(text[end])
}

// appendRuleMatches 收集一条规则在 text 里的全部命中。
func (s *Scanner) appendRuleMatches(dst []match, r rule, text string) []match {
	re, group := r.re, r.group
	limit := maxMatches + 1 - len(dst)
	var matches [][]int
	if group == 0 {
		matches = re.FindAllStringIndex(text, limit)
	} else {
		matches = re.FindAllStringSubmatchIndex(text, limit)
	}
	// 先检查候选窗口是否已满。等到排除代码引用后再判断，会静默漏掉窗口外的凭据。
	if len(matches) == limit {
		s.err = errTooMany
		return nil
	}
	for _, loc := range matches {
		start, end := loc[0], loc[1]
		if group > 0 {
			gi := group * 2
			if gi+1 >= len(loc) || loc[gi] < 0 {
				continue // 捕获组没有参与匹配
			}
			start, end = loc[gi], loc[gi+1]
		}
		if end <= start || (r.category == CategoryManaged && insideWord(text, start, end)) ||
			(r.assignment && nonLiteral(text[:loc[0]], text[loc[0]:start], text[start:end], text[end:])) ||
			(r.scheme && schemeProse(text[:loc[0]], text[loc[0]:start], text[start:end])) {
			continue
		}
		dst = append(dst, match{start: start, end: end, category: r.category, priority: r.priority, value: text[start:end]})
	}
	return dst
}

// Header、curl 参数和 JSON 字段都可能包含一整串 Cookie。只在外层引号或换行处结束；
// 每个值独立命中，不能把引号、后续参数或分号一起替换。
func (s *Scanner) appendCookieMatches(dst []match, text string) []match {
	headers := cookieHeaderRe.FindAllStringSubmatchIndex(text, maxMatches+1)
	if len(headers) > maxMatches {
		s.err = errTooMany
		return nil
	}
	end := 0
	for _, loc := range headers {
		if loc[0] < end {
			continue
		}
		start := loc[1]
		var quote byte
		if start < len(text) && (text[start] == '"' || text[start] == '\'') {
			quote = text[start]
			start++
		} else if loc[0] > 0 {
			// curl -H "Cookie: ..." 的引号在键名前。
			b := text[loc[0]-1]
			if b == '"' || b == '\'' {
				quote = b
			}
		}
		end = start
		for end < len(text) && text[end] != '\r' && text[end] != '\n' {
			if quote != 0 && text[end] == quote {
				break
			}
			if text[end] == '\\' && end+1 < len(text) && text[end+1] != '\r' && text[end+1] != '\n' {
				end++
			}
			end++
		}
		// 只有 Set-Cookie 首个值之后的 Path、Expires 等才是属性；Cookie 里它们可以是凭据名。
		for pos := start; pos < end; {
			next := end
			if i := strings.IndexByte(text[pos:end], ';'); i >= 0 {
				next = pos + i
			}
			dst = appendCookieValue(dst, text, pos, next, loc[2] >= 0 && pos != start)
			if len(dst) > maxMatches {
				return dst
			}
			pos = next + 1
		}
	}
	return dst
}

func appendCookieValue(dst []match, text string, start, end int, attribute bool) []match {
	for start < end && (text[start] == ' ' || text[start] == '\t') {
		start++
	}
	for end > start && (text[end-1] == ' ' || text[end-1] == '\t') {
		end--
	}
	eq := -1
	for i := start; i < end; i++ {
		if text[i] == '=' {
			eq = i
			break
		}
	}
	if eq < 0 {
		return dst
	}
	name := strings.ToLower(strings.TrimSpace(text[start:eq]))
	// 普通 Cookie 说明中偶尔也有等号，仅合法 cookie-pair 才作为头字段。
	if name == "" || strings.ContainsAny(name, " \t,，。；：") {
		return dst
	}
	if _, attr := cookieAttributes[name]; attribute && attr {
		return dst
	}
	vs, ve := eq+1, end
	if ve-vs >= 2 && text[vs] == '"' && text[ve-1] == '"' {
		vs++
		ve--
	}
	if ve <= vs {
		return dst
	}
	// 文档常出现 name=value 的解释、尖括号占位和根路径属性。
	value := text[vs:ve]
	if cookieTemplate.MatchString(value) || (name == "name" && strings.HasPrefix(value, "value ")) || (name == "path" && value == "/") {
		return dst
	}
	return append(dst, match{start: vs, end: ve, category: CategoryToken, priority: prioToken, value: value})
}

// dataURISpans 返回 text 里内嵌 data URI 的区间。
func dataURISpans(text string) []span {
	var out []span
	for _, loc := range dataURIRe.FindAllStringIndex(text, -1) {
		out = append(out, span{start: loc[0], end: loc[1]})
	}
	return out
}

// placeholder 返回 value 的占位符：HMAC-SHA256(本机密钥, scope || 0 || value) 的前
// 16 字节。同一请求内同一原值永远得到同一个占位符；万一撞上已映射到别的值、或
// 原文里本来就出现过的占位符，就换一个计数器重算。
func (s *Scanner) placeholder(value, text string, lookalike bool, category string) string {
	if ph, ok := s.byValue[value]; ok {
		return ph
	}
	for i := 0; ; i++ {
		mac := hmac.New(sha256.New, s.key)
		mac.Write([]byte(s.scope))
		mac.Write([]byte{0})
		mac.Write([]byte(value))
		if i > 0 {
			mac.Write([]byte{0})
			mac.Write([]byte(strconv.Itoa(i)))
		}
		sum := mac.Sum(nil)
		ph := placeholderPrefix + hex.EncodeToString(sum[:placeholderHexLen/2]) + "}}"
		if prev, ok := s.mapping[ph]; ok && prev != value {
			continue
		}
		if lookalike && strings.Contains(text, ph) {
			continue
		}
		s.mapping[ph] = value
		s.byValue[value] = ph
		s.remember(value, category)
		return ph
	}
}
