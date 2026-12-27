package metrics

import (
	"database/sql"
	"math"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 旧版只采集正文，不能把工具调用的正文时间当作完整输出时间。新增列保持可空，旧版仍可按原列写入。
func (s *Store) initRequestGeneration() error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(createRequestGenerationSQL); err != nil {
		return err
	}
	for _, name := range []string{"first_output_ms", "last_output_ms", "output_events"} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('request_generation') WHERE name=?)`, name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE request_generation ADD COLUMN " + name + " INTEGER"); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// 只从上游明确报告的细项扣除推理用量。缺失、矛盾或越界都不等同于零。
func reasoningCount(usage *canonical.Value, output int64) *int64 {
	if output <= 0 || output > 1<<40 {
		return nil
	}
	completion := usage.Lookup("completion_tokens_details")
	result := usage.Lookup("output_tokens_details")
	var count *int64
	for _, field := range []*canonical.Value{
		completion.Lookup("reasoning_tokens"), result.Lookup("reasoning_tokens"),
		result.Lookup("thinking_tokens"), usage.Lookup("reasoning_tokens"),
	} {
		if field.IsNull() {
			continue
		}
		n := billingCount(field)
		if n == nil || *n > output || (count != nil && *n != *count) {
			return nil
		}
		count = n
	}
	return count
}

func (s *Store) recordGeneration(tx *sql.Tx, id int64, p RecordParams, output int64) error {
	switch p.APIFormat {
	case "chat/completions", "messages", "responses", "gemini/generateContent", "gemini/streamGenerateContent":
	default:
		return nil
	}
	g := p.Generation
	reasoning := reasoningCount(p.Usage, output)
	if !p.Stream && reasoning == nil {
		return nil
	}
	// 有些兼容上游只在用量尾帧报告媒体等消耗。它们包含在输出总数中，却没有对应的可测速增量。
	for _, key := range []string{"completion_tokens_details", "output_tokens_details"} {
		d := p.Usage.Lookup(key)
		if d.Lookup("audio_tokens").Truthy() || d.Lookup("image_tokens").Truthy() || d.Lookup("rejected_prediction_tokens").Truthy() {
			g.Other = true
		}
	}
	var first, last, firstOutput, lastOutput, events, firstTokens *int64
	if p.Stream && g.Text.Events > 0 && g.Text.FirstMS >= 0 && g.Text.LastMS >= g.Text.FirstMS && g.Text.LastMS <= p.DurationMS {
		first, last = &g.Text.FirstMS, &g.Text.LastMS
	}
	// 仅有工具声明、结束标记或整段快照时，正文跨度不能代表工具参数的生成时间。
	w := g.Output
	covered := !g.Tools || (!g.Other && w.Events > g.Text.Events)
	if p.Stream && covered && w.Events > 0 && w.FirstMS >= 0 && w.LastMS >= w.FirstMS && w.LastMS <= p.DurationMS {
		firstOutput, lastOutput, events = &w.FirstMS, &w.LastMS, &w.Events
		if reasoning != nil && output > *reasoning && !g.Other && g.FirstBytes > 0 && g.OutputBytes >= g.FirstBytes {
			// 首批已在计时起点交付。按其占正文与参数总 UTF-8 字节数的比例估算，只用于展示。
			n := max(int64(1), int64(math.Round(float64(output-*reasoning)*float64(g.FirstBytes)/float64(g.OutputBytes))))
			firstTokens = &n
		}
	}
	_, err := tx.Stmt(s.stmtInsertGeneration).Exec(id, first, last, g.Text.Events, reasoning, firstTokens, g.Tools, g.Other, firstOutput, lastOutput, events)
	return err
}

type generationRow struct {
	first, last, events, reasoning, firstTokens, tools, other sql.NullInt64
	firstOutput, lastOutput, outputEvents                     sql.NullInt64
}

func (g generationRow) value(output int64) *canonical.Value {
	details := canonical.NewObjectOf(
		canonical.ObjectPair{Key: "first_text_ms", Value: nullableInt(g.first)},
		canonical.ObjectPair{Key: "last_text_ms", Value: nullableInt(g.last)},
		canonical.ObjectPair{Key: "text_events", Value: nullableInt(g.events)},
		canonical.ObjectPair{Key: "reasoning_tokens", Value: nullableInt(g.reasoning)},
		canonical.ObjectPair{Key: "estimated_first_tokens", Value: nullableInt(g.firstTokens)},
		canonical.ObjectPair{Key: "has_tool_calls", Value: nullableBool(g.tools)},
		canonical.ObjectPair{Key: "other_output", Value: nullableBool(g.other)},
	)
	if g.outputEvents.Valid {
		details.SetKey("first_output_ms", nullableInt(g.firstOutput))
		details.SetKey("last_output_ms", nullableInt(g.lastOutput))
		details.SetKey("output_events", nullableInt(g.outputEvents))
	}
	if g.reasoning.Valid {
		details.SetKey("non_reasoning_tokens", canonical.NewIntValue(output-g.reasoning.Int64))
	}
	return details
}
