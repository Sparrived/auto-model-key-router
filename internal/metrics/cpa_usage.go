package metrics

import (
	"context"
	"errors"
	"time"
)

// 与 request_metrics 独立，同一次网关请求不会在全局用量中重复累计。
const createCPAUsageSQL = `
CREATE TABLE IF NOT EXISTS cpa_usage (
    instance TEXT NOT NULL, execution TEXT NOT NULL, account TEXT NOT NULL,
    at INTEGER NOT NULL, model TEXT NOT NULL, success INTEGER NOT NULL, incomplete INTEGER NOT NULL,
    prompt INTEGER NOT NULL, completion INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
    image_request INTEGER NOT NULL DEFAULT 0, image_count INTEGER CHECK(image_count >= 0), billing_details TEXT,
    PRIMARY KEY(instance, execution)
);
CREATE INDEX IF NOT EXISTS idx_cpa_usage_account ON cpa_usage(account, at);
CREATE INDEX IF NOT EXISTS idx_cpa_usage_instance ON cpa_usage(instance, at);
CREATE INDEX IF NOT EXISTS idx_cpa_usage_time ON cpa_usage(at);`

// 老版本没有逐次生图证据，保留 NULL，不从模型名或请求次数回填张数。
func (s *Store) initCPAUsage() error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(createCPAUsageSQL); err != nil {
		return err
	}
	for _, column := range []struct{ name, definition string }{
		{"image_request", "INTEGER NOT NULL DEFAULT 0"},
		{"image_count", "INTEGER CHECK(image_count >= 0)"},
		{"billing_details", "TEXT"},
	} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('cpa_usage') WHERE name=?)`, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE cpa_usage ADD COLUMN " + column.name + " " + column.definition); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// CPAExecution 的实例、账号和执行标识均由采集端摘要化。不能传入 CPA 原始事件。
type CPAExecution struct {
	Account, Execution string
	QuotaRequest
}

const cpaRetention = 35 * 24 * time.Hour

// RecordCPAUsage 一批一个事务；空轮也清理过期事件。返回实际新增数。
func (s *Store) RecordCPAUsage(ctx context.Context, instance string, batch []CPAExecution) (int, error) {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	cutoff := nowBeijing().Add(-cpaRetention).Unix()
	if _, err := tx.ExecContext(ctx, `DELETE FROM cpa_usage WHERE at < ?`, cutoff); err != nil {
		return 0, err
	}
	if len(batch) == 0 {
		return 0, tx.Commit()
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO cpa_usage
		(instance, execution, account, at, model, success, incomplete, prompt, completion, cache_read, cache_write, image_request, image_count,billing_details)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(instance,execution) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int
	for _, e := range batch {
		if e.At < cutoff {
			continue
		}
		billing := e.Billing
		if e.Success && e.ImageCount != nil {
			billing.Images = e.ImageCount
		}
		if !e.Success {
			billing.Images = nil
			billing.VideoSeconds = nil
		}
		result, err := stmt.ExecContext(ctx, instance, e.Execution, e.Account, e.At, e.Model, e.Success, e.Incomplete,
			e.Prompt, e.Completion, e.CacheRead, e.CacheWrite, e.ImageRequest, e.ImageCount, billing.stored())
		if err != nil {
			return 0, err
		}
		added, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += int(added)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// CPAUsage 读取 (start,end]，失败与缺失用量的记录也必须交给校准器。
func (s *Store) CPAUsage(ctx context.Context, account string, start, end int64) ([]QuotaRequest, error) {
	const limit = 10000
	rows, err := s.readDB.QueryContext(ctx, `SELECT at,model,success,incomplete,prompt,completion,cache_read,cache_write,image_request,image_count,billing_details
		FROM cpa_usage WHERE account=? AND at>? AND at<=? AND at>=? ORDER BY at,rowid LIMIT ?`, account, start, end, nowBeijing().Add(-cpaRetention).Unix(), limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaRequest
	for rows.Next() {
		if len(out) == limit {
			return nil, errors.New("CPA 额度区间执行数超过 10000，无法完整估计")
		}
		var r QuotaRequest
		if err := rows.Scan(&r.At, &r.Model, &r.Success, &r.Incomplete, &r.Prompt, &r.Completion, &r.CacheRead, &r.CacheWrite, &r.ImageRequest, &r.ImageCount, &r.Billing); err != nil {
			return nil, err
		}
		if r.Success && r.Billing.Images == nil {
			r.Billing.Images = r.ImageCount
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CPAUsageTotals 按实例读取 (start,end]。单独保留未分类组，以免合计后掩盖缺失。
func (s *Store) CPAUsageTotals(ctx context.Context, instance string, start, end int64) (map[string][]QuotaRequest, error) {
	// SUM 会忽略 NULL，故必须先按张数是否已知拆组，不能让未知张数混入已知合计。
	rows, err := s.readDB.QueryContext(ctx, `SELECT account,model,success,incomplete,COUNT(*),SUM(prompt),SUM(completion),SUM(cache_read),SUM(cache_write),image_request,SUM(image_count),
		COALESCE(json_extract(billing_details,'$.requested_service_tier'),'') AS requested,
		COALESCE(json_extract(billing_details,'$.effective_service_tier'),'') AS effective,
		COALESCE(json_extract(billing_details,'$.service_tier'),'') AS response
		FROM cpa_usage WHERE instance=? AND at>? AND at<=? AND at>=?
		GROUP BY account,model,success,incomplete,image_request,image_count IS NULL,requested,effective,response
		ORDER BY account,model,success,incomplete,image_request,image_count IS NULL,requested,effective,response`, instance, start, end, nowBeijing().Add(-cpaRetention).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]QuotaRequest)
	for rows.Next() {
		var account string
		var r QuotaRequest
		if err := rows.Scan(&account, &r.Model, &r.Success, &r.Incomplete, &r.Count, &r.Prompt, &r.Completion, &r.CacheRead, &r.CacheWrite, &r.ImageRequest, &r.ImageCount,
			&r.Billing.RequestedServiceTier, &r.Billing.EffectiveServiceTier, &r.Billing.ServiceTier); err != nil {
			return nil, err
		}
		out[account] = append(out[account], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
