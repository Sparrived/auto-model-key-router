// 成本页的纯算术层。
//
// 三条口径不能散落在组件里：
//   1. 每桶成本必须和总额同源，都是 costParts 的四项相加；
//   2. 无单价返回 null，界面显示「—」，绝不退化成 0；
//   3. 覆盖率按 Token 算，不是按模型数算；模型数只放在 hint 里解释分子分母。

import type { BreakdownBucket, BreakdownGroup, MetricStats, UsageBreakdownResponse } from "@/lib/types";
import {
  costParts,
  estimateCost,
  formatCost,
  formatPrice,
  isPartial,
  lookupPrice,
  type CostParts,
  type PriceEntry,
  type PriceIndex,
} from "@/lib/pricing";

export interface CostModelRow {
  id: string;
  providerId: string | null;
  upstreamModel: string;
  displayName: string;
  entry: PriceEntry | null;
  stats: MetricStats;
  parts: CostParts | null;
  cost: number | null;
  partial: boolean;
  group: BreakdownGroup;
}

export interface CostSummary {
  rows: CostModelRow[];
  pricedRows: CostModelRow[];
  unpricedRows: CostModelRow[];
  totalCost: number;
  parts: CostParts;
  pricedTokens: number;
  allTokens: number;
  pricedRequests: number;
  coverage: number | null;
  modelCount: number;
  pricedModelCount: number;
  unpricedTokens: number;
  dayCount: number;
  pricedRequestCount: number;
  requestCount: number;
  partial: boolean;
}

function count(value: unknown): number {
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : 0;
}

function sumParts(rows: CostModelRow[]): CostParts {
  return rows.reduce<CostParts>((total, row) => {
    if (!row.parts) return total;
    return {
      input: total.input + row.parts.input,
      cacheRead: total.cacheRead + row.parts.cacheRead,
      cacheWrite: total.cacheWrite + row.parts.cacheWrite,
      output: total.output + row.parts.output,
    };
  }, { input: 0, cacheRead: 0, cacheWrite: 0, output: 0 });
}

function partsTotal(parts: CostParts): number {
  return parts.input + parts.cacheRead + parts.cacheWrite + parts.output;
}

function spanHours(data: UsageBreakdownResponse | undefined): number | null {
  if (!data?.buckets.length) return null;
  const first = Date.parse(data.buckets[0].started_at);
  const last = Date.parse(data.buckets[data.buckets.length - 1].started_at);
  if (!Number.isFinite(first) || !Number.isFinite(last) || last < first) return null;
  const bucket = Number(data.bucket_seconds) || 0;
  return (last - first + bucket * 1000) / 3_600_000;
}

export function buildCostSummary(
  index: PriceIndex | null,
  data: UsageBreakdownResponse | undefined,
  totalTokens: number,
  hours: number | null,
): CostSummary {
  const groups = data?.other ? [...data.groups, data.other] : data?.groups ?? [];
  const rows: CostModelRow[] = groups.map((group) => {
    const key = group.key;
    const providerId = typeof key === "string" ? null : key?.provider_id ?? null;
    const model = group === data?.other ? "" : typeof key === "string" ? key : key?.upstream_model_id ?? "";
    const entry = lookupPrice(index, model);
    const parts = group.stats.billing || count(group.stats.prompt_tokens) + count(group.stats.completion_tokens) > 0
      ? costParts(entry, group.stats) : null;
    const label = group === data?.other ? "其余模型" : model || "未归属";
    return {
      id: group === data?.other ? "__other__" : `${providerId ?? ""}/${model || "__unattributed__"}`,
      providerId,
      upstreamModel: label,
      displayName: label,
      entry,
      group,
      partial: isPartial(group.stats.billing),
      stats: group.stats,
      parts,
      cost: parts ? partsTotal(parts) : null,
    };
  });

  // 先按成本降序；没有定价的沉底，避免「—」排在金额中间看起来像一个 0 元模型。
  rows.sort((a, b) => {
    if (a.cost === null && b.cost === null) return count(b.stats.total_tokens) - count(a.stats.total_tokens);
    if (a.cost === null) return 1;
    if (b.cost === null) return -1;
    return b.cost - a.cost;
  });

  const pricedRows = rows.filter((row) => row.parts !== null);
  const unpricedRows = rows.filter((row) => row.parts === null);
  const parts = sumParts(pricedRows);
  const splitTokens = groups.reduce((sum, group) => sum + count(group.stats.total_tokens), 0);
  // 拆分接口的 total_groups 已包含 other；优先用它，覆盖率才与排行表同一分母。
  const allTokens = splitTokens > 0 ? splitTokens : totalTokens;
  const pricedTokens = pricedRows.reduce((sum, row) => sum + count(row.stats.billing?.priced_tokens ?? row.stats.total_tokens), 0);
  const pricedRequests = pricedRows.reduce((sum, row) => sum + count(row.stats.billing?.priced_requests ?? row.stats.requests), 0);
  const requestCount = groups.reduce((sum, group) => sum + count(group.stats.requests), 0);
  const windowHours = hours ?? spanHours(data);
  return {
    rows,
    pricedRows,
    unpricedRows,
    totalCost: partsTotal(parts),
    parts,
    pricedTokens,
    allTokens,
    pricedRequests,
    coverage: allTokens > 0 ? Math.min(1, pricedTokens / allTokens) : null,
    modelCount: rows.length,
    pricedModelCount: pricedRows.length,
    unpricedTokens: Math.max(0, allTokens - pricedTokens),
    partial: pricedRequests < requestCount || rows.some(row => row.partial || row.cost === null),
    dayCount: Math.max(1, Math.ceil((windowHours ?? 1) / 24)),
    pricedRequestCount: pricedRequests,
    requestCount,
  };
}

// 后端按桶返回的金额已逐请求选档；缺桶不得用整个窗口价格或聚合用量补齐。
export function costSeriesForGroup(
  group: BreakdownGroup,
  entry: PriceEntry | null,
  buckets: BreakdownBucket[],
): Array<number | null> {
  if (group.series.billing || group.stats.billing) {
    return buckets.map((_, i) => {
      const billing = group.series.billing?.[i];
      return billing ? estimateCost(null, { billing }) : null;
    });
  }
  return buckets.map((_, index) => {
    const usage = {
      prompt_tokens: group.series.prompt_tokens[index] ?? 0,
      completion_tokens: group.series.completion_tokens[index] ?? 0,
      cached_tokens: group.series.cached_tokens[index] ?? 0,
      // 拆分序列没有缓存写字段；按 0 计，并在页脚明确说明。
      cache_read_input_tokens: 0,
      cache_creation_input_tokens: 0,
    };
    return usage.prompt_tokens + usage.completion_tokens > 0 ? estimateCost(entry, usage) : null;
  });
}

export function money(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value) || value <= 0) return "—";
  return formatCost(value);
}

export function price(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return formatPrice(value);
}

export function compositionItems(parts: CostParts) {
  return [
    { id: "input", label: "输入", value: parts.input },
    { id: "cache-read", label: "缓存读", value: parts.cacheRead },
    { id: "cache-write", label: "缓存写", value: parts.cacheWrite },
    { id: "output", label: "输出", value: parts.output },
  ];
}
