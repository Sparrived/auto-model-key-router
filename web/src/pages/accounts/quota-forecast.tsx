import { memo } from "react";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatCompact, formatCount, formatDateTime } from "@/lib/format";
import { estimateCost, formatCost, loadPricing, lookupPrice, type PriceIndex } from "@/lib/pricing";
import { queryKeys } from "@/lib/query-keys";
import type { CPAQuotaWindow, QuotaCapacity, QuotaForecast } from "@/lib/types";
import { imageCounts, isImageWindow } from "./shared";

const labels = {
  warming: "正在积累样本",
  stale: "数据已过期，暂停预测",
  idle: "近期未观察到消耗",
  exhausted: "额度已耗尽",
  early: "预计重置前耗尽",
  sustainable: "预计可用至重置",
  unknown: "暂无法判断能否用至重置",
};

function percentagePoints(value?: number) {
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
  if (forecast?.status === "stale") return true;
  // 请求失败时页面仍可能保留上次成功的响应，不继续展示已过时的推算。
  const last = window.observed_at || forecast?.trend?.at(-1)?.at;
  if (last && !(Date.parse(last) <= now + 15_000 && Date.parse(last) + 600_000 > now)) return true;
  if (window.reset_at && !(Date.parse(window.reset_at) - offset > now)) return true;
  if (isImageWindow(window) && !last) return true;
  return Boolean(forecast?.exhaust_at && Date.parse(forecast.exhaust_at) <= now);
}

export function QuotaForecastRow({ window, now, offset = 0 }: { window: CPAQuotaWindow; now: number; offset?: number }) {
  const { forecast } = window;
  if (!forecast && !window.image_quota) return null;
  const image = isImageWindow(window);
  if (staleForecast(window, now, offset)) {
    const q = window.image_quota;
    return <div className="mt-1 text-meta text-ink-3">
      {q && q.requests > 0 && <p>上次观测：{imageCounts(q.requests, q.images, q.unknown_requests)}</p>}
      <p>{labels.stale}</p>
    </div>;
  }
  return <>
    {forecast && <ForecastDetails forecast={forecast} />}
    {image && window.image_quota && <ImageEstimate quota={window.image_quota} />}
    {!image && forecast?.capacity ? (
      <CapacityDetails capacity={forecast.capacity} remaining={window.remaining} />
    ) : null}
    {forecast?.analysis ? <HistoryDetails analysis={forecast.analysis} image={image} /> : null}
  </>;
}

function ImageEstimate({ quota }: { quota: NonNullable<CPAQuotaWindow["image_quota"]> }) {
  const { requests, images, unknown_requests, partial, total_images, remaining_images, per_image, historical_per_image, cycles, confidence, reason } = quota;
  const level = confidence && { low: "低", medium: "中", high: "高" }[confidence];
  return <div className="mt-1 space-y-0.5 text-meta tabular-nums text-ink-3">
    {(requests > 0 || images != null) && <p>本周期观测到 {imageCounts(requests, images, unknown_requests)}</p>}
    {partial && requests > 0 && <p className="text-warn-ink">仅覆盖本周期部分用量</p>}
    {remaining_images != null && <p className="font-medium text-ink-2">预计剩余约 {formatCount(remaining_images)} 张</p>}
    {reason && <p>{reason}</p>}
    {(total_images != null || per_image != null || historical_per_image != null) && <details>
      <summary className="cursor-pointer">生图估算依据{level && ` · 可信度${level}`}</summary>
      {total_images != null && <p>整窗约 {formatCount(total_images)} 张</p>}
      {per_image != null && <p>每张约消耗 {percentagePoints(per_image)} 个百分点</p>}
      {historical_per_image != null && <p>历史每张约消耗 {percentagePoints(historical_per_image)} 个百分点{cycles != null && `（${formatCount(cycles)} 个周期）`}</p>}
      <p>分辨率和生成参数会影响实际消耗，估计值不是套餐承诺。</p>
    </details>}
  </div>;
}

function HistoryDetails({ analysis, image }: { analysis: NonNullable<QuotaForecast["analysis"]>; image: boolean }) {
  const { cycles, backtests, mae, utilization, utilization_cycles } = analysis;
  const typical_tokens = image ? undefined : analysis.typical_tokens;
  const confidence = image ? undefined : analysis.confidence;
  const level = confidence && { low: "低", medium: "中", high: "高" }[confidence];
  if (typical_tokens == null && !level && mae == null && utilization == null) return null;
  return (
    <details className="mt-1 text-meta tabular-nums text-ink-3" title="">
      <summary className="cursor-pointer">历史分析{level && ` · 可信度${level}`}</summary>
      {typical_tokens != null && <p>典型整窗容量 {formatCompact(typical_tokens)} Token{cycles != null && `（${cycles} 个周期）`}，可信度反映历史容量的一致性。</p>}
      {mae != null && <p>30 分钟预测平均绝对误差 {percentagePoints(mae)} 个百分点{backtests != null && `（${backtests} 次回测）`}</p>}
      {utilization != null && <p>额度利用率 {percentagePoints(utilization)}%{utilization_cycles != null && `（${utilization_cycles} 个周期）`}</p>}
    </details>
  );
}

const unavailable = {
  ambiguous: "无法确定请求归属",
  incomplete: "请求用量记录不完整",
  insufficient: "有效样本不足",
  external: "检测到可能的外部消耗",
};

function capacityGap({ reason, samples, span_seconds, drop, required_drop, requests }: QuotaCapacity) {
  switch (reason) {
    case "coverage": return "等待用量记录覆盖本段观测";
    case "reset": return "缺少有效的重置时间";
    case "mixed": return "额度池用量混合，无法单独归属";
    case "samples": return `已观测 ${samples ?? 0} 次，还需 ${Math.max(0, 3 - (samples ?? 0))} 次`;
    case "span": return `已观测 ${Math.floor((span_seconds ?? 0) / 60)} 分钟，还需 ${Math.ceil(Math.max(0, 600 - (span_seconds ?? 0)) / 60)} 分钟`;
    case "requests": return `已归属 ${requests ?? 0} 次请求，还需 ${Math.max(0, 3 - (requests ?? 0))} 次`;
    case "drop": {
      const decrease = drop ?? 0;
      const gap = required_drop == null ? "" : `，还需下降 ${percentagePoints(Math.max(0, required_drop - decrease))} 个百分点`;
      return `已下降 ${percentagePoints(decrease)} 个百分点${gap}`;
    }
  }
}

// usage 是观测段内实际用量；漏算任一模型，反推整窗时会放大低估误差。
function usageCost(index: PriceIndex | null | undefined, usage: QuotaCapacity["usage"]) {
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
    return <div className="text-meta text-ink-3">容量暂不可估：{capacityGap(capacity) ?? unavailable[status]}</div>;
  }
  if (capacity.retained) {
    return <div className="mt-1 text-meta tabular-nums text-ink-3">
      <p>预计剩余 {formatCompact(remaining_tokens)} Token · 整窗约 {formatCompact(total_tokens)} Token</p>
      <p>沿用本周期{capacity.estimated_at ? ` ${formatDateTime(capacity.estimated_at)} ` : ""}的 Token 估计，不估算金额。</p>
      {capacity.reason && <p>{capacityGap(capacity)}</p>}
    </div>;
  }
  const total = windowCost(prices.data, capacity);
  const left = total != null && remaining != null && remaining >= 0 && remaining <= 1 ? total * remaining : null;
  const sample = [capacity.samples != null && `${capacity.samples} 个观测点`,
    capacity.span_seconds != null && `跨度 ${Math.floor(capacity.span_seconds / 60)} 分钟`,
    requests != null && `${formatCount(requests)} 次请求`, drop != null && `额度下降 ${percentagePoints(drop)} 个百分点`];
  return (
    <details className="mt-1 text-meta tabular-nums text-ink-3" title="">
      <summary className="cursor-pointer text-ink-2">
        {capacity.provisional && <span className="text-warn-ink">初估 · 低可信度 · </span>}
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
  const rate = percentagePoints(forecast.rate_per_hour);
  const budget = percentagePoints(forecast.budget_per_hour);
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
