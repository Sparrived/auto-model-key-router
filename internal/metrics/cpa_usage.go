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
    PRIMARY KEY(instance, execution)
);
CREATE INDEX IF NOT EXISTS idx_cpa_usage_account ON cpa_usage(account, at);
CREATE INDEX IF NOT EXISTS idx_cpa_usage_instance ON cpa_usage(instance, at);
CREATE INDEX IF NOT EXISTS idx_cpa_usage_time ON cpa_usage(at);`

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
		(instance, execution, account, at, model, success, incomplete, prompt, completion, cache_read, cache_write)
		VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(instance,execution) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	var n int
	for _, e := range batch {
		if e.At < cutoff {
			continue
		}
		result, err := stmt.ExecContext(ctx, instance, e.Execution, e.Account, e.At, e.Model, e.Success, e.Incomplete, e.Prompt, e.Completion, e.CacheRead, e.CacheWrite)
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
	rows, err := s.readDB.QueryContext(ctx, `SELECT at,model,success,incomplete,prompt,completion,cache_read,cache_write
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
		if err := rows.Scan(&r.At, &r.Model, &r.Success, &r.Incomplete, &r.Prompt, &r.Completion, &r.CacheRead, &r.CacheWrite); err != nil {
			return nil, err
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
	rows, err := s.readDB.QueryContext(ctx, `SELECT account,model,success,incomplete,COUNT(*),SUM(prompt),SUM(completion),SUM(cache_read),SUM(cache_write)
		FROM cpa_usage WHERE instance=? AND at>? AND at<=? AND at>=?
		GROUP BY account,model,success,incomplete ORDER BY account,model,success,incomplete`, instance, start, end, nowBeijing().Add(-cpaRetention).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]QuotaRequest)
	for rows.Next() {
		var account string
		var r QuotaRequest
		if err := rows.Scan(&account, &r.Model, &r.Success, &r.Incomplete, &r.Count, &r.Prompt, &r.Completion, &r.CacheRead, &r.CacheWrite); err != nil {
			return nil, err
		}
		out[account] = append(out[account], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
