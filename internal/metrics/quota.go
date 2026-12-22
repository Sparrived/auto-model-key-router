package metrics

import (
	"context"
	"time"
)

// 与请求指标独立：主键支持按窗口顺序读取，时间索引用于跨窗口淘汰。
const createQuotaSamplesSQL = `
CREATE TABLE IF NOT EXISTS quota_samples (
    window_key TEXT NOT NULL,
    observed_at INTEGER NOT NULL,
    remaining REAL NOT NULL,
    reset_at INTEGER NOT NULL,
    attributable INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (window_key, observed_at)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_quota_samples_time ON quota_samples(observed_at);`

const quotaRetention = 7 * 24 * time.Hour

// 一期快照没有请求归属证据，升级后仍可用于速度预测，但不能反推容量。
func (s *Store) initQuotaSamples() error {
	if _, err := s.writeDB.Exec(createQuotaSamplesSQL); err != nil {
		return err
	}
	var exists bool
	if err := s.writeDB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('quota_samples') WHERE name='attributable')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		_, err := s.writeDB.Exec(`ALTER TABLE quota_samples ADD COLUMN attributable INTEGER NOT NULL DEFAULT 0`)
		return err
	}
	return nil
}

// QuotaSample 只存窗口标识的哈希与额度读数。At、Reset 为 Unix 秒，Remaining 为 0～1。
type QuotaSample struct {
	Key          string
	At           int64
	Remaining    float64
	Reset        int64
	Attributable bool
}

// RecordQuotaSamples 每轮巡检共用一个事务。同一窗口重复返回相同观测时间时，不产生新样本。
func (s *Store) RecordQuotaSamples(ctx context.Context, samples []QuotaSample) error {
	if len(samples) == 0 {
		return nil
	}
	// 独立表不使用请求写入的共享预编译语句。由单连接写池串行化，等连接时仍可取消。
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowBeijing()
	cutoff := now.Add(-quotaRetention).Unix()
	if _, err := tx.ExecContext(ctx, `DELETE FROM quota_samples WHERE observed_at < ?`, cutoff); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO quota_samples (window_key, observed_at, remaining, reset_at, attributable)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(window_key, observed_at) DO UPDATE SET attributable=0
		WHERE excluded.attributable=0 AND quota_samples.attributable=1`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, p := range samples {
		if p.Key == "" || p.At < cutoff || p.At > now.Unix() || !(p.Remaining >= 0 && p.Remaining <= 1) {
			continue
		}
		if _, err := stmt.ExecContext(ctx, p.Key, p.At, p.Remaining, p.Reset, p.Attributable); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// QuotaHistory 按观测时间升序返回最近七天内不早于 since（Unix 秒）的样本。
func (s *Store) QuotaHistory(ctx context.Context, key string, since int64) ([]QuotaSample, error) {
	now := nowBeijing()
	since = max(since, now.Add(-quotaRetention).Unix())
	rows, err := s.readDB.QueryContext(ctx, `SELECT observed_at, remaining, reset_at, attributable FROM quota_samples
		WHERE window_key = ? AND observed_at BETWEEN ? AND ? ORDER BY observed_at`, key, since, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var history []QuotaSample
	for rows.Next() {
		p := QuotaSample{Key: key}
		if err := rows.Scan(&p.At, &p.Remaining, &p.Reset, &p.Attributable); err != nil {
			return nil, err
		}
		history = append(history, p)
	}
	return history, rows.Err()
}
