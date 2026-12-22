package metrics

import (
	"path/filepath"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestEmptyOutputHistoryUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.sqlite3")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	// 模拟升级前的成功记录：即便用量相同，也不能推断历史请求是否静默。
	if _, err := s.writeDB.Exec(`DROP TRIGGER delete_request_empty_output; DROP TABLE request_empty_output`); err != nil {
		t.Fatal(err)
	}
	status := int64(200)
	p := RecordParams{ModelID: "m", KeyName: "k", AccessKeyID: "caller", StatusCode: &status}
	if err := s.Record(p); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	p.EmptyOutput = true
	for _, failed := range []bool{true, false} {
		p.Failed = failed
		if err := s.Record(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	key, err := s.KeyStats("m", "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	access, err := s.AccessKeyUsage(AccessKeyUsageParams{AccessKeyID: "caller"})
	if err != nil {
		t.Fatal(err)
	}
	for name, items := range map[string][]*canonical.Value{
		"history": historyItems(t, s, RequestHistoryParams{}),
		"key":     key.Lookup("recent_requests").Arr,
		"access":  access.Lookup("recent_requests").Arr,
	} {
		if len(items) != 3 || !items[0].Lookup("success").Truthy() || items[1].Lookup("success").Truthy() {
			t.Fatalf("%s 成功/失败状态异常", name)
		}
		if marked, ok := items[0].Lookup("empty_output").AsBool(); !ok || !marked || items[1].Obj.Has("empty_output") || items[2].Obj.Has("empty_output") {
			t.Errorf("%s 仅显式静默且成功的记录应含 empty_output:true", name)
		}
	}
}
