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
	CREATE INDEX IF NOT EXISTS quota_capacity_age ON quota_capacity_cycles(observed_at);
	CREATE TABLE IF NOT EXISTS quota_image_cycles (
		window_key TEXT NOT NULL, reset_at INTEGER NOT NULL, observed_at INTEGER NOT NULL,
		drop_fraction REAL NOT NULL, images INTEGER NOT NULL,
		PRIMARY KEY(window_key,reset_at)
	) WITHOUT ROWID;
	CREATE INDEX IF NOT EXISTS quota_image_age ON quota_image_cycles(observed_at);`)
	return err
}

const capacityRetentionSeconds = 90 * 86400

// 图片保留实测降幅与输出数，不能把张数写入 Token 代表值或对每次页面刷新重复加权。
func (s *Store) RecordImageCycle(ctx context.Context, p QuotaSample, drop float64, images int64) error {
	if p.Key == "" || p.Reset <= p.At || !(drop > 0 && drop <= 1) || images <= 0 {
		return nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM quota_image_cycles WHERE observed_at < ?`, p.At-capacityRetentionSeconds); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO quota_image_cycles(window_key,reset_at,observed_at,drop_fraction,images)
		VALUES(?,COALESCE((SELECT reset_at FROM quota_image_cycles WHERE window_key=? AND reset_at BETWEEN ? AND ? LIMIT 1),?),?,?,?)
		ON CONFLICT(window_key,reset_at) DO UPDATE SET observed_at=excluded.observed_at,drop_fraction=excluded.drop_fraction,images=excluded.images
		WHERE excluded.drop_fraction>drop_fraction`, p.Key, p.Key, p.Reset-2, p.Reset+2, p.Reset, p.At, drop, images)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ImageCycleRates(ctx context.Context, p QuotaSample) ([]float64, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT drop_fraction/images FROM quota_image_cycles WHERE window_key=? AND reset_at<=? AND observed_at>=? AND ABS(reset_at-?)>2 ORDER BY reset_at`, p.Key, p.At, p.At-capacityRetentionSeconds, p.Reset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rates []float64
	for rows.Next() {
		var rate float64
		if err := rows.Scan(&rate); err != nil {
			return nil, err
		}
		rates = append(rates, rate)
	}
	return rates, rows.Err()
}

// CurrentQuotaCapacity 只返回同一周期内已经产生的代表值。不能拿未来观测或回升前的估计兜底。
func (s *Store) CurrentQuotaCapacity(ctx context.Context, p QuotaSample) (tokens, at int64) {
	err := s.readDB.QueryRowContext(ctx, `SELECT c.total_tokens,c.observed_at FROM quota_capacity_cycles c
		WHERE c.window_key=? AND c.reset_at BETWEEN ? AND ? AND c.observed_at BETWEEN ? AND ?
		AND NOT EXISTS (SELECT 1 FROM (SELECT remaining,lag(remaining) OVER (ORDER BY observed_at) AS prev,
			reset_at,attributable FROM quota_samples WHERE window_key=? AND observed_at BETWEEN c.observed_at AND ?)
			WHERE remaining>prev OR ABS(reset_at-?)>2 OR attributable=0)
		ORDER BY c.observed_at DESC LIMIT 1`, p.Key, p.Reset-2, p.Reset+2, p.At-int64(quotaRetention.Seconds()), p.At, p.Key, p.At, p.Reset).Scan(&tokens, &at)
	if err != nil {
		return 0, 0
	}
	return tokens, at
}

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
