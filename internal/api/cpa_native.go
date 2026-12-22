package api

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

// 宿主只在 collect_usage 打开时安装通道标志。配置循环移除标志后，旧回调不能复活采集。
func (s *Server) enableNativeUsage(key string) {
	initial := cpaPollState{native: true, status: "warming"}
	if v, loaded := s.usagePolls.LoadOrStore(key, initial); loaded && !v.(cpaPollState).native {
		s.usagePolls.CompareAndSwap(key, v, initial)
	}
}

type nativeUsageFrame struct {
	Session string         `json:"session"`
	Seq     uint64         `json:"seq"`
	At      int64          `json:"at"`
	Dropped uint64         `json:"dropped"`
	Event   *cpaUsageEvent `json:"event"`
}

// HandleWorkerUsage 由进程管理器在校验本次启动的管道标识后按序调用。nil 表示进程已经退出。
func (s *Server) HandleWorkerUsage(id string, payload []byte) {
	spec, ok := s.boundWorker(id)
	if !ok || s.WithQuotaHistory == nil {
		return
	}
	key := cpaUsageID(id, "http://127.0.0.1:"+strconv.Itoa(spec.Port))
	v, _ := s.usagePolls.Load(key)
	prev, _ := v.(cpaPollState)
	if !prev.native {
		return
	}
	next := cpaPollState{native: true, status: "error"}
	defer func() { s.usagePolls.CompareAndSwap(key, prev, next) }()
	if payload == nil {
		next.status = "warming"
		return
	}
	now := time.Now().Unix()
	var frame nativeUsageFrame
	if len(payload) > 8192 || json.Unmarshal(payload, &frame) != nil || frame.Session == "" || frame.Seq == 0 || frame.At <= 0 || frame.At > now+1 {
		return
	}
	if prev.session == frame.Session && frame.Seq <= prev.seq {
		next = prev
		return
	}
	var rows []metrics.CPAExecution
	if frame.Event != nil {
		row, valid := frame.Event.execution(key)
		if !valid || row.At > now+1 {
			return
		}
		rows = []metrics.CPAExecution{row}
	}
	s.WithQuotaHistory(func(store *metrics.Store) {
		// 满载时宁可明确标记断采，也不让慢库长时间堵住 Worker 输出。
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		if len(rows) > 0 || prev.store != store || now-prev.checked >= 3600 {
			if _, err := store.RecordCPAUsage(ctx, key, rows); err != nil {
				return
			}
			next.checked = now
		} else {
			next.checked = prev.checked
		}
		const stale = 15
		next.store = store
		next.session, next.seq, next.dropped = frame.Session, frame.Seq, frame.Dropped
		if now-frame.At >= stale {
			return
		}
		next.retention = stale
		next.since, next.until = frame.At, frame.At
		if prev.session == frame.Session && (prev.seq+1 != frame.Seq || prev.dropped != frame.Dropped || frame.At < prev.until) {
			return
		}
		if prev.status == "active" && prev.store == store && prev.session == frame.Session && frame.At-prev.until < stale {
			next.since = prev.since
		}
		next.status = "active"
	})
}
