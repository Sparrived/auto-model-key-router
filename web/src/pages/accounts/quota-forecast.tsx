import { memo } from "react";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatCompact, formatCount, formatDateTime } from "@/lib/format";
import { estimateCost, formatCost, loadPricing, lookupPrice, type PriceIndex } from "@/lib/pricing";
import { queryKeys } from "@/lib/query-keys";
import type { CPAQuotaWindow, QuotaCapacity, QuotaForecast } from "@/lib/types";

const labels = {
  warming: "正在积累样本",
  stale: "数据已过期，暂停预测",
  idle: "近期未观察到消耗",
  exhausted: "额度已耗尽",
  early: "预计重置前耗尽",
  sustainable: "预计可用至重置",
  unknown: "暂无法判断能否用至重置",
};

function pointsPerHour(value?: number) {
  if (value == null || !Number.isFinite(value) || value < 0) return null;
  if (value > 0 && value < 0.0001) return "<0.01";
  return (value * 100).toLocaleString("zh-CN", { maximumFractionDigits: 2 });
}

// 巡检间隔不一定相等。横轴按实际时间，纵轴固定为 0–100%，避免放大小幅波动。
function RemainingTrend({ trend }: Pick<QuotaForecast, "trend">) {
  if (!trend?.length) return null;
  const points = trend.map(({ at, remaining }) => ({ time: Date.parse(at), remaining }))
    .filter(({ time, remaining }) => Number.isFinite(time) && Number.isFinite(remaining) && remaining >= 0 && remaining <= 1)
    .sort((a, b) => a.time - b.time);
  const first = points[0];
  const last = points.at(-1);
  if (!first || !last || first.time === last.time) return null;
  const span = last.time - first.time;
  const coords = points.map(({ time, remaining }) => `${(time - first.time) / span * 80},${2 + (1 - remaining) * 20}`);
  const describe = ({ time, remaining }: typeof first) => `${formatDateTime(new Date(time))} ${(remaining * 100).toFixed(1)}%`;
  const title = `剩余额度趋势：${describe(first)} → ${describe(last)}`;
  return (
    <svg role="img" aria-label={title} viewBox="0 0 80 24" className="h-6 w-20 shrink-0 text-ink-2">
      <title>{title}</title>
      <path d="M0 2H80 M0 22H80" stroke="currentColor" opacity="0.15" />
      <polyline points={coords.join(" ")} fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinejoin="round" />
    </svg>
  );
}

export function staleForecast(window: CPAQuotaWindow, now: number, offset = 0) {
  const { forecast } = window;
  if (!forecast || forecast.status === "stale") return true;
  // 请求失败时页面仍可能保留上次成功的响应，不继续展示已过时的推算。
  const last = forecast.trend?.at(-1)?.at;
  return Boolean((last && Date.parse(last) + 600_000 <= now) || (window.reset_at && Date.parse(window.reset_at) - offset <= now)
    || (forecast.exhaust_at && Date.parse(forecast.exhaust_at) <= now));
}

export function QuotaForecastRow({ window, now, offset = 0 }: { window: CPAQuotaWindow; now: number; offset?: number }) {
  const { forecast } = window;
  if (!forecast) return null;
  if (staleForecast(window, now, offset)) {
    return <div className="mt-1 text-meta text-ink-3">{labels.stale}</div>;
  }
  return <>
    <ForecastDetails forecast={forecast} />
    {forecast.capacity ? (
      <CapacityDetails capacity={forecast.capacity} remaining={window.remaining} />
    ) : null}
    {forecast.analysis ? <HistoryDetails analysis={forecast.analysis} /> : null}
  </>;
}

function HistoryDetails({ analysis }: { analysis: NonNullable<QuotaForecast["analysis"]> }) {
  const { typical_tokens, cycles, confidence, backtests, mae, utilization, utilization_cycles } = analysis;
  const level = confidence && { low: "低", medium: "中", high: "高" }[confidence];
  if (typical_tokens == null && !level && mae == null && utilization == null) return null;
  return (
    <details className="mt-1 text-meta tabular-nums text-ink-3" title="">
      <summary className="cursor-pointer">历史分析{level && ` · 可信度${level}`}</summary>
      {typical_tokens != null && <p>典型整窗容量 {formatCompact(typical_tokens)} Token{cycles != null && `（${cycles} 个周期）`}，可信度反映历史容量的一致性。</p>}
      {mae != null && <p>30 分钟预测平均绝对误差 {pointsPerHour(mae)} 个百分点{backtests != null && `（${backtests} 次回测）`}</p>}
      {utilization != null && <p>额度利用率 {pointsPerHour(utilization)}%{utilization_cycles != null && `（${utilization_cycles} 个周期）`}</p>}
    </details>
  );
}

const unavailable = {
  ambiguous: "无法确定请求归属",
  incomplete: "请求用量记录不完整",
  insufficient: "有效样本不足",
  external: "检测到可能的外部消耗",
};

// usage 是观测段内实际用量；漏算任一模型，反推整窗时会放大低估误差。
export function usageCost(index: PriceIndex | null | undefined, usage: QuotaCapacity["usage"]) {
  if (!index || !usage?.length) return null;
  let cost = 0;
  for (const row of usage) {
    const amount = estimateCost(lookupPrice(index, row.upstream_model_id), row);
    if (amount == null) return null;
    cost += amount;
  }
  return cost;
}

export function windowCost(index: PriceIndex | null | undefined, { usage, drop }: QuotaCapacity) {
  const cost = usageCost(index, usage);
  return cost != null && drop && drop > 0 && drop <= 1 ? cost / drop : null;
}

export function useUsagePrices(enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.pricing(),
    queryFn: () => loadPricing(api.pricing),
    enabled,
    staleTime: 60 * 60 * 1000,
    retry: false,
  });
}

const CapacityDetails = memo(function CapacityDetails({ capacity, remaining }: { capacity: QuotaCapacity; remaining?: number }) {
  const { status, requests, drop, total_tokens, remaining_tokens } = capacity;
  const prices = useUsagePrices(status === "estimated" && !!capacity.usage?.length);
  if (status !== "estimated") {
    return <div className="text-meta text-ink-3">容量暂不可估：{unavailable[status]}</div>;
  }
  const total = windowCost(prices.data, capacity);
  const left = total != null && remaining != null && remaining >= 0 && remaining <= 1 ? total * remaining : null;
  const sample = [requests != null && `${formatCount(requests)} 次请求`, drop != null && `额度下降 ${pointsPerHour(drop)} 个百分点`];
  return (
    <details className="mt-1 text-meta tabular-nums text-ink-3" title="">
      <summary className="cursor-pointer text-ink-2">
        预计剩余 {formatCompact(remaining === 0 ? 0 : remaining_tokens)} Token{left != null ? ` · 等效 ${formatCost(left)}` : ""}
      </summary>
      <div className="mt-1 space-y-0.5">
        <p>整窗约 {formatCompact(total_tokens)} Token{total != null ? ` · 等效 ${formatCost(total)}` : ""}</p>
        <p>{sample.filter(Boolean).join(" · ")}</p>
        {total == null ? <p>{prices.isFetching ? "正在读取模型单价" : "用量或模型单价不全，不估算金额"}</p>
          : prices.data?.error ? <p>价格目录未更新，使用旧单价</p> : null}
        <p>按近期模型和用量组合粗估，等效 API 价值不是余额。其他客户端的消耗可能导致低估。</p>
      </div>
    </details>
  );
});

const ForecastDetails = memo(function ForecastDetails({ forecast }: { forecast: QuotaForecast }) {
  const { status, exhaust_at, trend } = forecast;
  const time = status === "early" && exhaust_at ? formatDateTime(exhaust_at) : "-";
  const tone = status === "early" ? "text-warn-ink" : status === "sustainable" ? "text-good-ink"
    : status === "exhausted" ? "text-critical-ink" : "text-ink-3";
  const rate = pointsPerHour(forecast.rate_per_hour);
  const budget = pointsPerHour(forecast.budget_per_hour);
  const pace = [rate !== null && `消耗 ${rate}`, budget !== null && `预算 ${budget}`].filter(Boolean).join(" · ");
  return (
    <div className="mt-1 text-meta tabular-nums" title="按最近一小时内连续观测的平均消耗速度估计。预算指将剩余额度均摊到重置前的每小时用量。">
      <div className="flex flex-wrap items-center justify-between gap-x-2">
        <span className={tone}>{time !== "-" ? `预计 ${time} 耗尽` : labels[status] ?? labels.unknown}</span>
        <RemainingTrend trend={trend} />
      </div>
      {pace && status !== "stale" && status !== "exhausted" ? (
        <div className="text-ink-3">{pace} 个百分点/小时</div>
      ) : null}
    </div>
  );
});
