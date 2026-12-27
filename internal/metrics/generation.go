package metrics

import (
	"database/sql"
	"math"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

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
	// 有些兼容上游只在用量尾帧报告非正文消耗。它们包含在输出总数中，却没有对应的文本增量。
	for _, key := range []string{"completion_tokens_details", "output_tokens_details"} {
		d := p.Usage.Lookup(key)
		if d.Lookup("audio_tokens").Truthy() || d.Lookup("image_tokens").Truthy() || d.Lookup("rejected_prediction_tokens").Truthy() {
			g.Other = true
		}
	}
	var first, last, firstTokens *int64
	if p.Stream && g.Events > 0 && g.FirstMS >= 0 && g.LastMS >= g.FirstMS && g.LastMS <= p.DurationMS {
		first, last = &g.FirstMS, &g.LastMS
		if reasoning != nil && output > *reasoning && !g.Tools && !g.Other && g.FirstBytes > 0 && g.TextBytes >= g.FirstBytes {
			// 首批正文已在计时起点交付，可能包含多个 Token。没有模型分词器，
			// 按首批占全部正文的 UTF-8 字节比例估算，只用于展示，不改写用量。
			n := max(int64(1), int64(math.Round(float64(output-*reasoning)*float64(g.FirstBytes)/float64(g.TextBytes))))
			firstTokens = &n
		}
	}
	_, err := tx.Stmt(s.stmtInsertGeneration).Exec(id, first, last, g.Events, reasoning, firstTokens, g.Tools, g.Other)
	return err
}

type generationRow struct {
	first, last, events, reasoning, firstTokens, tools, other sql.NullInt64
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
	if g.reasoning.Valid {
		details.SetKey("non_reasoning_tokens", canonical.NewIntValue(output-g.reasoning.Int64))
	}
	return details
}
