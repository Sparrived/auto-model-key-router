package redact

import (
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
)

func TestCredentialsInText(t *testing.T) {
	cfg := &config.RouterConfig{LocalAPIKey: "opaque-managed-value",
		Providers:  []config.ProviderConfig{{Keys: []config.ProviderKeyConfig{{APIKey: "opaque-provider-key"}}}},
		Workspaces: []config.WorkspaceConfig{{APIKey: "space-admin-value", InferenceKey: "space-inference-value"}},
		AccessKeys: []config.AccessKeyConfig{{Key: "shared-access-value"}},
	}
	policy := config.CredentialRedactionConfig{
		Rules:      []config.RedactionRule{{Name: "工号", Pattern: `EMP-[0-9]+`}},
		Exceptions: []string{"EMP-100", "opaque-managed-value"},
	}
	text := "EMP-100 EMP-200 opaque-managed-value opaque-provider-key space-admin-value space-inference-value shared-access-value\n" +
		"Authorization: Bearer testtoken123\r\nCookie: session=hidden1; other=hidden2\r\n" +
		"sk-abcdefgh1234567890 DATABASE_PASSWORD=something123 redis://:redisPass@localhost/0\n" +
		"-----BEGIN PRIVATE KEY-----\nabcd1234\n-----END PRIVATE KEY-----"
	for _, scope := range []string{"local", "other"} {
		s, err := New(cfg, policy, scope)
		if err != nil {
			t.Fatal(err)
		}
		masked := s.Text(text)
		if !strings.HasPrefix(masked, "EMP-100 {{AMKR_") || !strings.Contains(masked, "@localhost/0") || s.Err() != nil {
			t.Fatalf("例外、连接结构或扫描状态异常：%s", masked)
		}
		for _, secret := range []string{"EMP-200", "opaque-managed-value", "opaque-provider-key", "space-admin-value", "space-inference-value", "shared-access-value", "testtoken123", "hidden1", "hidden2", "abcdefgh", "something123", "redisPass", "abcd1234"} {
			if strings.Contains(masked, secret) {
				t.Errorf("未遮蔽测试值 %q", secret)
			}
		}
		if s.Counts()["managed"] != 5 || s.Counts()["custom"] != 1 {
			t.Fatalf("类别统计异常：%v", s.Counts())
		}
	}
}

func TestProtocolHistoryAndSignedParts(t *testing.T) {
	root, err := canonical.ParseString(`{
	  "model":"keep", "tools":[{"description":"keep"}],
	  "messages":[{"role":"tool","tool_call_id":"keep","content":"{\"password\":\"tiny\"}"},
	    {"role":"assistant","content":[{"type":"thinking","thinking":"keep","signature":"keep"},{"type":"text","text":"keep"}]},
	    {"role":"assistant","tool_calls":[{"function":{"name":"keep","arguments":"{\"api_key\":\"short\"}"}}]}],
	  "input":[{"role":"user","content":"keep"},{"type":"function_call_output","call_id":"keep","output":"keep"}],
	  "contents":[{"parts":[{"text":"keep","thoughtSignature":"keep"},{"functionResponse":{"response":{"password":"tiny"}}}]}]
	}`)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.RouterConfig{LocalAPIKey: "keep"}
	s, err := New(cfg, config.CredentialRedactionConfig{}, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(root); err != nil {
		t.Fatal(err)
	}
	got := canonical.DumpsOrdered(root)
	if strings.Contains(got, "tiny") || strings.Contains(got, "short") || strings.Count(got, "{{AMKR_") != 6 {
		t.Fatalf("普通正文或嵌套参数处理错误：%s", got)
	}
	for _, fragment := range []string{`"model":"keep"`, `"tool_call_id":"keep"`, `"description":"keep"`, `"thinking":"keep","signature":"keep"`, `"text":"keep","thoughtSignature":"keep"`, `"call_id":"keep"`, `"name":"keep"`} {
		if !strings.Contains(got, fragment) {
			t.Fatalf("控制字段被改写：%s", fragment)
		}
	}
}

func TestScopeAndFailClosed(t *testing.T) {
	p := config.CredentialRedactionConfig{Categories: []string{"managed"}}
	cfg := &config.RouterConfig{LocalAPIKey: "opaque-demo"}
	var tokens []string
	for _, scope := range []string{"A", "A", "B"} {
		s, err := New(cfg, p, scope)
		if err != nil {
			t.Fatal(err)
		}
		if s.Text("Cookie: k=demo12345") != "Cookie: k=demo12345" {
			t.Fatal("关闭的类别仍命中")
		}
		tokens = append(tokens, s.Text(cfg.LocalAPIKey))
		if err := s.Apply(canonical.NewObjectOf(canonical.ObjectPair{Key: "input", Value: canonical.NewString(strings.Repeat("opaque-demo ", 4097))})); err == nil {
			t.Fatal("超过匹配上限必须拒绝")
		}
	}
	if tokens[0] != tokens[1] || tokens[0] == tokens[2] || tokens[0] == cfg.LocalAPIKey {
		t.Fatal("占位符必须同域稳定、跨域隔离")
	}
}

func TestCredentialTextBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		values     []string
	}{
		{"行内请求头", `curl -H "Cookie: pref=redtest998; user=otherdemo999" https://example.invalid`, []string{"redtest998", "otherdemo999"}},
		{"JSON 多个 Cookie", `{"Cookie":"sid=abcDemo908; user=otherdemo999","keep":"ok"}`, []string{"abcDemo908", "otherdemo999"}},
		{"转义密码", `{"password":"fake\"SUFFIX-88329","keep":"visible"}`, []string{`fake\"SUFFIX-88329`}},
		{"中文短密码", `密码：测例123`, []string{"测例123"}},
		{"短密码", `{"password":"d3m0"}`, []string{"d3m0"}},
		{"环境变量引用", `const password = process.env.DB_PASSWORD`, nil},
		{"比较运算符", `if password == providedValue && user != nil {}`, nil},
		{"参数类型", `function login(password: string) {}`, nil},
		{"JSON 短密码后换行", "{\"password\":\n \"t0-q\"}", []string{"t0-q"}},
		{"说明性文本", `token: generation`, nil},
		{"Cookie 属性", `Set-Cookie: session=tok-abc; Path=/app; SameSite=None; HttpOnly`, []string{"tok-abc"}},
		{"引号和反斜线", `DB_PASSWORD='p\w\'x'`, []string{`p\w\'x`}},
		{"并列请求头", `curl -H 'Cookie: p=demo-xa1; x=demo-xb2' -H "Cookie: k=demo-xc3" --url https://example.invalid`, []string{"demo-xa1", "demo-xb2", "demo-xc3"}},
		{"不省略实值", `password=process.env.BAD-literal`, []string{"process.env.BAD-literal"}},
		{"令牌字面量", `TOKEN="generation"`, []string{"generation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(nil, config.CredentialRedactionConfig{}, "test")
			if err != nil {
				t.Fatal(err)
			}
			masked := s.Text(tc.text)
			if s.Err() != nil || len(s.Mapping()) != len(tc.values) {
				t.Fatalf("检测结果异常：%s，%v", masked, s.Err())
			}
			for _, value := range tc.values {
				if strings.Contains(masked, value) {
					t.Fatalf("遗漏敏感值：%s", masked)
				}
			}
			for token, value := range s.Mapping() {
				masked = strings.ReplaceAll(masked, token, value)
			}
			if masked != tc.text {
				t.Fatalf("损坏了无关内容：%s", masked)
			}
		})
	}
}

func TestCredentialTextRuns(t *testing.T) {
	const key = "fixture-opaque-Z074"
	root, err := canonical.ParseString(`{
	  "messages":[
	    {"role":"user","content":[{"type":"text","text":"a fixture-"},{"type":"text","text":"opaque-"},{"type":"text","text":"Z074 b"}]},
	    {"role":"assistant","reasoning_content":"fixture-opaque-Z074","content":"done"},
	    {"role":"assistant","content":[{"type":"text","text":"fixture-"},{"type":"thinking","signature":"sig","thinking":"unchanged"},{"type":"text","text":"opaque-Z074"}]}],
	  "contents":[{"parts":[{"text":"fixture-"},{"text":"opaque-Z074"}]}],
	  "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"fixture-"},{"type":"input_text","text":"opaque-Z074"}]},
	    {"type":"message","role":"assistant","text":"fixture-opaque-Z074"},
	    {"role":"assistant","text":"visible","reasoning_content":"fixture-opaque-Z074"}]
	}`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(&config.RouterConfig{LocalAPIKey: key}, config.CredentialRedactionConfig{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(root); err != nil {
		t.Fatal(err)
	}
	got := canonical.DumpsOrdered(root)
	if s.Counts()[CategoryManaged] != 6 || strings.Count(got, "{{AMKR_") != 6 || len(s.Mapping()) != 1 || strings.Contains(got, key) {
		t.Fatalf("跨块或推理正文没有按相同密钥遮蔽：%s", got)
	}
	if strings.Count(got, "opaque-Z074") != 1 || !strings.Contains(got, `"signature":"sig","thinking":"unchanged"`) || !strings.Contains(got, `"text":"a {{AMKR_`) || !strings.Contains(got, `"text":" b"`) {
		t.Fatalf("不应跨签名块拼接或破坏无关文本：%s", got)
	}
}

func TestCredentialCandidateLimit(t *testing.T) {
	s, err := New(nil, config.CredentialRedactionConfig{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	// 候选在排除引用之前已触达上限，不能让末尾的真实赋值随原文放行。
	got := s.Text(strings.Repeat("password=process.env.PASS\n", maxMatches+1) + "password=end-of-page-password")
	if s.Err() == nil && strings.Contains(got, "end-of-page-password") {
		t.Fatal("引用填满扫描窗口后遗漏真实密码")
	}
}

func TestConversationKeepsOrdinaryText(t *testing.T) {
	factory := NewFactory(nil, config.CredentialRedactionConfig{})
	for _, text := range []string{
		"Give me a basic introduction to JavaScript. Compare HTTP Basic authentication with Bearer authentication.",
		"忘记密码：点击这里重置。密码：至少 8 位，包含数字和字母。",
		"Reset password: follow the instructions. 输出 token: 12345678 个。",
		`if (password===expected) { const password = req.body.password; }`,
		`password = getpass.getpass(); export DB_PASSWORD="${DB_PASSWORD}"`,
		"PWD=/home/user/work\ntoken: optimization strategies for long context",
		`curl -H "Authorization: Bearer $ACCESS_TOKEN" https://example.invalid`,
		"Tell me about the flag bearer ceremony. 忘记密码：如何重置？",
		"输入 token: 12345678, output token: 11223344, total: 23569022",
		`const { password: rawPassword } = credentials; const password = await readPassword();`,
		`Cookie: session=<session_id>; Path=/; HttpOnly`,
		"Cookie: 用于记录偏好；缓存 max-age=600 秒。",
		`export API_KEY=$OPENAI_API_KEY; DB_PASSWORD=$DB_PASSWORD`,
		`login(password: Optional[str]); password = getSecret("db");`,
		`const password = input("请输入密码："); password = os.environ["DATABASE_PASSWORD"]`,
	} {
		s, err := factory("local")
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Text(text); got != text || s.Err() != nil || len(s.Counts()) != 0 {
			t.Errorf("不应改写会话：%q -> %q (%v)", text, got, s.Err())
		}
	}
}

func TestConversationDoesNotExemptCredentials(t *testing.T) {
	// 非字面量判断不得覆盖真实配置值、显式认证头、字面密码、自定义值或已有命中。
	s, err := New(&config.RouterConfig{LocalAPIKey: "basic principles"}, config.CredentialRedactionConfig{
		Rules: []config.RedactionRule{{Name: "保留检测", Pattern: `req[.]body[.]password`}},
	}, "local")
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"Explain basic principles", "basic principles"},
		{"password = req.body.password", "req.body.password"},
		{"Authorization: Bearer authentication", "authentication"},
		{"Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"},
		{"Bearer testtoken123", "testtoken123"},
		{`{"Authorization":"Bearer secretletters"}`, "secretletters"},
		{"token: 55555555", "55555555"},
		{`password="string"`, "string"},
		{"密码：请使用12345", "请使用12345"},
		{"Cookie: path=/secret-test; name=other", "/secret-test"},
		{`{"password":"process.env.PASSWORD"}`, "process.env.PASSWORD"},
		{"密码：短密码123", "短密码123"},
		{"password: abcdefgh", "abcdefgh"},
		{"token: 12345678", "12345678"},
		{"Cookie: name=not-an-example; user=otherTest", "otherTest"},
		{`DB_PASSWORD=$FakeValue123`, "$FakeValue123"},
		{`{"password":"$FakeValue123"}`, "$FakeValue123"},
		{`password: FakeValue123(勿外传)`, "FakeValue123"},
		{`token: fake123[已过期]`, "fake123"},
		{`password=FakeValue123(expired)`, "FakeValue123"},
		{`management_key=fixture-mgmt-key`, "fixture-mgmt-key"},
		{`{"worker_key":"fixture-worker-key"}`, "fixture-worker-key"},
	} {
		if got := s.Text(pair[0]); s.Err() != nil || strings.Contains(got, pair[1]) || !strings.Contains(got, "{{AMKR_") {
			t.Errorf("遗漏明确凭据：%q", got)
		}
	}
}

func TestConversationShortManagedValues(t *testing.T) {
	// 本地兼容服务可能只配置了简单的占位 Key，不能把普通单词或年份拆开。
	cfg := &config.RouterConfig{LocalAPIKey: "test", Providers: []config.ProviderConfig{{Keys: []config.ProviderKeyConfig{{APIKey: "1"}, {APIKey: "ollama"}}}}}
	s, err := New(cfg, config.CredentialRedactionConfig{}, "local")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"请解释 pytest 和 gofmt 的区别。明天 10:30 开会，房间 101。", "git checkout latest; report contest results", "Help me install ollamaClient and run tests."} {
		if got := s.Text(text); got != text || s.Err() != nil {
			t.Errorf("短 Key 不应切开自然词：%q", got)
		}
	}
	for _, text := range []string{"我的密钥是test。", "Authorization: Bearer 1", "api_key=ollama", "test"} {
		if got := s.Text(text); s.Err() != nil || !strings.Contains(got, "{{AMKR_") {
			t.Errorf("独立的受管值漏检：%q", got)
		}
	}
}
