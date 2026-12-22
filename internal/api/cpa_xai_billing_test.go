package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFillXAIBilling(t *testing.T) {
	t.Run("zero and no windows", func(t *testing.T) {
		var method, path string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method, path = r.Method, r.URL.Path
			io.WriteString(w, `{"status_code":200,"body":"{\"config\":{\"monthlyLimit\":{\"val\":0},\"used\":{\"val\":0}}}"}`)
		}))
		defer srv.Close()
		a := &cpaAccount{Provider: "xai", AuthIndex: "idx"}
		fillXAIBilling(context.Background(), cpaManagementClient{baseURL: srv.URL, key: "test", http: srv.Client()}, a)
		if method != "POST" || path != "/v8/management/requests/api-call" {
			t.Fatalf("method=%q path=%q", method, path)
		}
		if len(a.Summary) != 2 || a.Summary[0].Value != 0 || a.Summary[1].Value != 0 {
			t.Fatalf("summary=%+v", a.Summary)
		}
		if len(a.Windows) != 0 {
			t.Fatal("unexpected windows")
		}
	})
	t.Run("原值兼容数字字符串，不推断同一计费周期", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"status_code":200,"body":"{\"config\":{\"monthlyLimit\":{\"val\":100},\"used\":{\"val\":\"12.5\"}}}"}`)
		}))
		defer srv.Close()
		a := &cpaAccount{Provider: "xai", AuthIndex: "idx"}
		fillXAIBilling(t.Context(), cpaManagementClient{baseURL: srv.URL, key: "test", http: srv.Client()}, a)
		if len(a.Windows) != 0 || len(a.Summary) != 2 || a.Summary[0].Value != 12.5 || a.Summary[1].Value != 100 {
			t.Fatalf("账单原值或窗口异常：%+v %+v", a.Summary, a.Windows)
		}
	})
	t.Run("无效数值不补零或污染已有指标", func(t *testing.T) {
		for _, raw := range []string{`null`, `-1`, `"NaN"`, `"Inf"`, `"1e500"`, `"5%"`, `true`} {
			if got := appendXAIVal([]cpaQuotaMetric{{Value: 2}}, "xai_used", "", []byte(raw)); len(got) != 1 || got[0].Value != 2 {
				t.Errorf("无效值 %s 未忽略：%+v", raw, got)
			}
		}
	})
	t.Run("disabled no send", func(t *testing.T) {
		called := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
		}))
		defer srv.Close()
		a := &cpaAccount{Provider: "xai", AuthIndex: "idx", Disabled: true}
		fillXAIBilling(context.Background(), cpaManagementClient{baseURL: srv.URL, key: "test", http: srv.Client()}, a)
		if called {
			t.Fatal("request sent for disabled account")
		}
	})
	t.Run("error no raw", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"status_code":500,"body":"secret-raw-payload"}`)
		}))
		defer srv.Close()
		a := &cpaAccount{Provider: "xai", AuthIndex: "idx"}
		fillXAIBilling(context.Background(), cpaManagementClient{baseURL: srv.URL, key: "test", http: srv.Client()}, a)
		if a.QuotaError == "" || strings.Contains(a.QuotaError, "secret-raw-payload") {
			t.Fatalf("quota error=%q", a.QuotaError)
		}
	})
}
