package metrics

import (
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestRequestMediaSideTableAndCleanupTrigger(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir + "/metrics.db")
	if err != nil {
		t.Fatalf("Open metrics: %v", err)
	}
	defer store.Close()

	status := int64(502)
	upStatus := int64(200)
	usage := mustCanonicalMetrics(t, `{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15,"billing_details":{"images":1}}`)
	err = store.Record(RecordParams{
		ModelID: "flow-banana-3", KeyName: "main", StatusCode: &status, Failed: true,
		Usage: usage, DurationMS: 1234, APIFormat: "images/edits", ProviderID: strpMetrics("prov"), RequestedModelID: strpMetrics("alias-banana"),
		MediaDownstreamPath: "images/edits", UpstreamPath: "/v1/chat/completions", UpstreamStatus: &upStatus,
		MediaAdapter: "chat_completions", MediaProfile: "flow", ErrorStage: "media_parse", MediaDownloadMS: 42,
		MediaTaskID: "video_amkr_task1", CredentialName: "main-credential",
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	// 非媒体请求不写 request_media 旁挂行。
	okStatus := int64(200)
	if err := store.Record(RecordParams{ModelID: "chat", KeyName: "k", StatusCode: &okStatus, APIFormat: "chat/completions"}); err != nil {
		t.Fatal(err)
	}

	var count, mediaRows int
	if err := store.readDB.QueryRow(`SELECT COUNT(*) FROM request_metrics`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := store.readDB.QueryRow(`SELECT COUNT(*) FROM request_media`).Scan(&mediaRows); err != nil {
		t.Fatal(err)
	}
	if count != 2 || mediaRows != 1 {
		t.Fatalf("request_metrics=%d request_media=%d，期望 2/1", count, mediaRows)
	}

	var adapter, upPath, stage, cred, taskID string
	var gotUpStatus int64
	if err := store.readDB.QueryRow(`SELECT adapter, upstream_path, error_stage, credential_name, task_id, upstream_status FROM request_media`).
		Scan(&adapter, &upPath, &stage, &cred, &taskID, &gotUpStatus); err != nil {
		t.Fatal(err)
	}
	if adapter != "chat_completions" || upPath != "/v1/chat/completions" || stage != "media_parse" || cred != "main-credential" || taskID != "video_amkr_task1" || gotUpStatus != 200 {
		t.Fatalf("request_media 列内容错误: %s %s %s %s %s %d", adapter, upPath, stage, cred, taskID, gotUpStatus)
	}

	// 删除主表行时触发器必须连带清理 request_media（与 request_billing 一致）。
	if _, err := store.writeDB.Exec(`DELETE FROM request_metrics`); err != nil {
		t.Fatal(err)
	}
	if err := store.readDB.QueryRow(`SELECT COUNT(*) FROM request_media`).Scan(&mediaRows); err != nil {
		t.Fatal(err)
	}
	if mediaRows != 0 {
		t.Fatalf("删除主表后 request_media 应被触发器清理，剩余 %d", mediaRows)
	}
}

func strpMetrics(s string) *string { return &s }

func mustCanonicalMetrics(t *testing.T, raw string) *canonical.Value {
	t.Helper()
	v, err := canonical.ParseString(raw)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
