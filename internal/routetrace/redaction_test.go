package routetrace

import (
	"bytes"
	"testing"
)

func TestRedactionProjection(t *testing.T) {
	// 外部规则名、匹配内容和诊断字符串不能进入管理追踪，受限视图连命中类型也不能看到。
	e, ok := (Event{Kind: "redaction", Result: ptr("mask"), Reason: ptr("sensitive-sample"),
		Counts: map[string]int{"api_key": 2, "custom": 1, "sensitive-sample": 3}, DurationMS: ptr(int64(4))}).safe()
	if !ok {
		t.Fatal("未记录脱敏事件")
	}
	d := document{Events: []Event{e}}
	full, err := d.project(true)
	if err != nil || !bytes.Contains(full, []byte(`"api_key":2`)) || !bytes.Contains(full, []byte(`"custom":1`)) || !bytes.Contains(full, []byte(`"result":"mask"`)) || bytes.Contains(full, []byte("sensitive-sample")) {
		t.Fatalf("管理投影未按白名单展示：%s, %v", full, err)
	}
	restricted, err := d.project(false)
	if err != nil || bytes.Contains(restricted, []byte("redaction")) || bytes.Contains(restricted, []byte("api_key")) {
		t.Fatalf("受限投影暴露命中信息：%s, %v", restricted, err)
	}
}
