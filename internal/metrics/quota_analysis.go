package metrics

import "context"

// 仅保留周期代表值，不保存请求明细或凭据。保留期比快照长，便于周/月窗口积累历史。
func (s *Store) initQuotaAnalysis() error {
	_, err := s.writeDB.Exec(`CREATE TABLE IF NOT EXISTS quota_capacity_cycles (
		window_key TEXT NOT NULL,
		reset_at INTEGER NOT NULL,
		observed_at INTEGER NOT NULL,
		drop_fraction REAL NOT NULL,
		total_tokens INTEGER NOT NULL,
		PRIMARY KEY (window_key, reset_at)
	) WITHOUT ROWID;
	CREATE INDEX IF NOT EXISTS quota_capacity_age ON quota_capacity_cycles(observed_at);`)
	return err
}

const capacityRetentionSeconds = 90 * 86400

// RecordQuotaCapacity 同周期取降幅最大的一次，降低整数百分比的舍入误差；
// 降幅相同时采用较新的读数。与速度预测一样，容忍相对重置时间换算的两秒抖动。
func (s *Store) RecordQuotaCapacity(ctx context.Context, p QuotaSample, drop float64, tokens int64) error {
	if p.Key == "" || p.At <= 0 || p.Reset <= p.At || tokens <= 0 || !(drop > 0 && drop <= 1) {
		return nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM quota_capacity_cycles WHERE observed_at < ?`, p.At-capacityRetentionSeconds); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO quota_capacity_cycles
		(window_key, reset_at, observed_at, drop_fraction, total_tokens)
		VALUES (?, COALESCE((SELECT reset_at FROM quota_capacity_cycles
			WHERE window_key = ? AND reset_at BETWEEN ? AND ? LIMIT 1), ?), ?, ?, ?)
		ON CONFLICT(window_key, reset_at) DO UPDATE SET
			observed_at=excluded.observed_at, drop_fraction=excluded.drop_fraction, total_tokens=excluded.total_tokens
		WHERE excluded.drop_fraction > drop_fraction OR
			(excluded.drop_fraction = drop_fraction AND excluded.observed_at > observed_at)`,
		p.Key, p.Key, p.Reset-2, p.Reset+2, p.Reset, p.At, drop, tokens)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// QuotaCapacityHistory 只取在观测时已结束的周期，当前估计不参与自身校准。
func (s *Store) QuotaCapacityHistory(ctx context.Context, key string, at int64) ([]int64, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT total_tokens FROM quota_capacity_cycles
		WHERE window_key=? AND reset_at <= ? AND observed_at >= ? ORDER BY total_tokens`, key, at, at-capacityRetentionSeconds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var totals []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		totals = append(totals, n)
	}
	return totals, rows.Err()
}
