package metrics

import (
	"context"
	"errors"

	"github.com/Sparrived/auto-model-key-router/internal/pricing"
)

// 只归属新请求。观测秒与主表 created_at 取自同一时刻，不在查询时解析带微秒的本地时间。
// 删除请求时一并清掉归属，不依赖各连接是否启用 SQLite 外键。
const createRequestQuotaSQL = `
CREATE TABLE IF NOT EXISTS request_quota (
    request_id INTEGER PRIMARY KEY,
    observed_at INTEGER NOT NULL,
    endpoint TEXT,
    credential TEXT
);
CREATE INDEX IF NOT EXISTS idx_request_quota_endpoint ON request_quota(endpoint, observed_at) WHERE endpoint IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_request_quota_credential ON request_quota(credential, observed_at) WHERE credential IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS delete_request_quota AFTER DELETE ON request_metrics BEGIN
    DELETE FROM request_quota WHERE request_id = OLD.id;
END;`

const insertRequestQuotaSQL = `INSERT INTO request_quota(request_id, observed_at, endpoint, credential) VALUES (?, ?, ?, ?)`

// QuotaRequest 表示一次上游尝试。失败和缺用量尝试也要交给估计器识别。
type QuotaRequest struct {
	Billing      BillingDetails
	Billed       *pricing.Charge `json:"-"`
	Count        int64           // CPA 汇总行的执行次数；普通逐请求记录不使用。
	Incomplete   bool            // CPA 未提供完整的 Token 分类，不能按零成本处理。
	ImageRequest bool            // 生图执行标识与 Token 用量完整性相互独立。
	ImageCount   *int64          // nil 表示未知，不得与明确返回零张混用；汇总时为该组的已知总张数。

	At                                        int64
	Model                                     string
	Success                                   bool
	Prompt, Completion, CacheRead, CacheWrite int64
}

// QuotaUsage 只按一种指纹读取 (start, end] 内的全部尝试，超限时不返回局部统计。
func (s *Store) QuotaUsage(ctx context.Context, endpoint, credential string, start, end int64) ([]QuotaRequest, error) {
	if (endpoint == "") == (credential == "") {
		return nil, errors.New("额度归属必须且只能指定一种指纹")
	}
	column, key := "endpoint", endpoint
	if credential != "" {
		column, key = "credential", credential
	}
	const limit = 10000
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT q.observed_at, COALESCE(m.upstream_model_id, ''), m.success,
		       m.prompt_tokens, m.completion_tokens,
		       COALESCE(NULLIF(m.cache_read_input_tokens, 0), m.cached_tokens), m.cache_creation_input_tokens, rb.billing_details
		FROM request_quota q JOIN request_metrics m ON m.id = q.request_id
		LEFT JOIN request_billing rb ON rb.request_id=q.request_id
		WHERE q.`+column+` = ? AND q.observed_at > ? AND q.observed_at <= ?
		ORDER BY q.observed_at, q.request_id LIMIT ?`, key, start, end, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var requests []QuotaRequest
	for rows.Next() {
		if len(requests) == limit {
			return nil, errors.New("额度区间请求数超过 10000，无法完整估计")
		}
		var r QuotaRequest
		if err := rows.Scan(&r.At, &r.Model, &r.Success, &r.Prompt, &r.Completion, &r.CacheRead, &r.CacheWrite, &r.Billing); err != nil {
			return nil, err
		}
		requests = append(requests, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return requests, nil
}
