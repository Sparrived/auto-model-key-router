// L3 详情抽屉内的单窗口结构化分析卡：
// 把原先塞在卡片下方的一堆 <p> + <details> 重构为清晰的可视化仪表卡（轨道条 + 放大趋势图 + 消耗/预算条 + 容量格 + 历史格）。

import { memo } from "react";
import { AlertTriangle, CheckCircle2, Clock, Image as ImageIcon } from "lucide-react";
import { formatCompact, formatCount, formatDateTime } from "@/lib/format";
import { formatCost, type PriceIndex } from "@/lib/pricing";
import type { CPAQuotaWindow, QuotaCapacity, QuotaForecast } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { MiniTrendSvg, QuotaBar } from "./quota-bar";
import { percentagePoints, staleForecast, windowCost } from "./quota-forecast";
import { clampPercent, imageCounts, isImageWindow, quotaTone, verboseCountdown } from "./shared";

const FORECAST_LABELS: Record<QuotaForecast["status"], { text: string; tone: "good" | "warn" | "critical" | "neutral" }> = {
  warming: { text: "正在积累样本", tone: "neutral" },
  stale: { text: "数据已过期，暂停预测", tone: "neutral" },
  idle: { text: "近期未观察到消耗", tone: "neutral" },
  exhausted: { text: "额度已耗尽", tone: "critical" },
  early: { text: "预计重置前耗尽", tone: "warn" },
  sustainable: { text: "预计可用至重置", tone: "good" },
  unknown: { text: "暂无法判断能否用至重置", tone: "neutral" },
};

const UNAVAILABLE_REASONS: Record<Exclude<QuotaCapacity["status"], "estimated">, string> = {
  ambiguous: "无法确定请求归属",
  incomplete: "请求用量记录不完整",
  insufficient: "有效样本不足",
  external: "检测到可能的外部消耗",
};

const CONFIDENCE_LABELS: Record<"low" | "medium" | "high", { text: string; tone: "warn" | "neutral" | "good" }> = {
  low: { text: "可信度低", tone: "warn" },
  medium: { text: "可信度中", tone: "neutral" },
  high: { text: "可信度高", tone: "good" },
};

function capacityGapDisplay(cap: QuotaCapacity): { label: string; progress?: number } {
  switch (cap.reason) {
    case "coverage": return { label: "等待用量记录覆盖本段观测" };
    case "reset": return { label: "缺少有效的重置时间" };
    case "mixed": return { label: "额度池用量混合，无法单独归属" };
    case "samples": {
      const done = cap.samples ?? 0;
      return { label: `已观测 ${done} / 3 次（还需 ${Math.max(0, 3 - done)} 次）`, progress: Math.min(1, done / 3) };
    }
    case "span": {
      const mins = Math.floor((cap.span_seconds ?? 0) / 60);
      return { label: `已观测 ${mins} / 10 分钟（还需 ${Math.ceil(Math.max(0, 600 - (cap.span_seconds ?? 0)) / 60)} 分钟）`, progress: Math.min(1, (cap.span_seconds ?? 0) / 600) };
    }
    case "requests": {
      const done = cap.requests ?? 0;
      return { label: `已归属 ${done} / 3 次请求（还需 ${Math.max(0, 3 - done)} 次）`, progress: Math.min(1, done / 3) };
    }
    case "drop": {
      const decrease = cap.drop ?? 0;
      const req = cap.required_drop;
      const gap = req == null ? "" : `，还需下降 ${percentagePoints(Math.max(0, req - decrease))} 个百分点`;
      return {
        label: `已下降 ${percentagePoints(decrease)} 个百分点${gap}`,
        progress: req && req > 0 ? Math.min(1, decrease / req) : undefined,
      };
    }
    default:
      return { label: cap.status !== "estimated" ? UNAVAILABLE_REASONS[cap.status] : "" };
  }
}

export const QuotaWindowDetailCard = memo(function QuotaWindowDetailCard({
  window: win,
  now,
  offset = 0,
  threshold,
  prices,
}: {
  window: CPAQuotaWindow;
  now: number;
  offset?: number;
  threshold?: number;
  prices?: PriceIndex | null;
}) {
  const remaining = clampPercent(win.remaining);
  const tone = quotaTone(remaining);
  const image = isImageWindow(win);
  const forecast = win.forecast;
  const stale = Boolean((forecast || win.image_quota) && staleForecast(win, now, offset));
  const resetText = verboseCountdown(win, offset, now);

  const rate = forecast?.rate_per_hour;
  const budget = forecast?.budget_per_hour;
  const rateText = percentagePoints(rate);
  const budgetText = percentagePoints(budget);
  const overBudget = rate != null && budget != null && budget > 0 && rate > budget;

  const capacity = !image && !stale ? forecast?.capacity : undefined;
  const imageQuota = image ? win.image_quota : undefined;
  const analysis = !stale ? forecast?.analysis : undefined;

  const totalCost = capacity?.status === "estimated" && !capacity.retained ? windowCost(prices, capacity) : null;
  const leftCost = totalCost != null && remaining >= 0 && remaining <= 1 ? totalCost * remaining : null;

  return (
    <div className="space-y-3 rounded-panel border border-rule bg-panel p-3.5 tabular-nums">
      <QuotaBar
        window={win}
        now={now}
        offset={offset}
        threshold={threshold}
        prices={prices}
        compact={false}
      />

      <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-ink-3">
        <div className="flex flex-wrap items-center gap-2">
          {resetText ? (
            <span className="inline-flex items-center gap-1 text-ink-2">
              <Clock aria-hidden className="size-3 text-ink-3" />
              {resetText}
            </span>
          ) : null}
          <span>{win.source === "passive" ? "CPA 采集" : "现场查询"}</span>
          {win.observed_at ? <span>观测于 {formatDateTime(win.observed_at)}</span> : null}
        </div>
        {threshold && threshold > 0 ? (
          <span>提前冻结底限 {Math.round(threshold * 1000) / 10}%</span>
        ) : null}
      </div>

      {/* 预测与趋势区 */}
      {stale ? (
        <div className="rounded-control bg-sunken/60 px-3 py-2 text-meta text-ink-3">
          {imageQuota && imageQuota.requests > 0 ? (
            <div className="mb-0.5 text-ink-2">上次观测：{imageCounts(imageQuota.requests, imageQuota.images, imageQuota.unknown_requests)}</div>
          ) : null}
          <div>数据已过期，暂停预测</div>
        </div>
      ) : forecast ? (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-control bg-sunken/55 px-3 py-2.5">
          <div className="min-w-0 flex-1 space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone={FORECAST_LABELS[forecast.status]?.tone ?? "neutral"} dot>
                {forecast.status === "early" && forecast.exhaust_at
                  ? `预计 ${formatDateTime(forecast.exhaust_at)} 耗尽`
                  : FORECAST_LABELS[forecast.status]?.text ?? "状态未知"}
              </Badge>
              {forecast.status === "sustainable" ? (
                <CheckCircle2 aria-hidden className="size-3.5 text-good-ink" />
              ) : null}
            </div>
            {(rateText !== null || budgetText !== null) && forecast.status !== "exhausted" ? (
              <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-meta">
                {rateText !== null ? (
                  <span className={overBudget ? "font-medium text-warn-ink" : "text-ink-2"}>
                    当前消耗 <strong className="font-mono">{rateText}</strong> pp/h
                  </span>
                ) : null}
                {budgetText !== null ? (
                  <span className="text-ink-3">
                    安全预算 <strong className="font-mono text-ink-2">{budgetText}</strong> pp/h
                  </span>
                ) : null}
              </div>
            ) : null}
          </div>
          {forecast.trend?.length ? (
            <MiniTrendSvg trend={forecast.trend} width={140} height={36} tone={tone} />
          ) : null}
        </div>
      ) : null}

      {/* 生图容量卡 */}
      {!stale && imageQuota ? (
        <div className="space-y-2 rounded-control border border-rule bg-sunken/35 p-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="inline-flex items-center gap-1.5 text-meta font-medium text-ink-2">
              <ImageIcon aria-hidden className="size-3.5 text-ink-3" />
              生图容量估算
            </span>
            {imageQuota.confidence ? (
              <Badge tone={CONFIDENCE_LABELS[imageQuota.confidence].tone}>
                {CONFIDENCE_LABELS[imageQuota.confidence].text}
              </Badge>
            ) : null}
          </div>
          <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
            {imageQuota.remaining_images != null ? (
              <div className="rounded-control bg-panel p-2">
                <div className="text-[11px] text-ink-3">预计剩余</div>
                <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">约 {formatCount(imageQuota.remaining_images)} 张</div>
              </div>
            ) : null}
            {imageQuota.total_images != null ? (
              <div className="rounded-control bg-panel p-2">
                <div className="text-[11px] text-ink-3">整窗约计</div>
                <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">{formatCount(imageQuota.total_images)} 张</div>
              </div>
            ) : null}
            {imageQuota.per_image != null ? (
              <div className="rounded-control bg-panel p-2">
                <div className="text-[11px] text-ink-3">单张消耗</div>
                <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">{percentagePoints(imageQuota.per_image)} pp</div>
              </div>
            ) : null}
          </div>
          {(imageQuota.requests > 0 || imageQuota.images != null) ? (
            <div className="flex flex-wrap items-center gap-2 text-meta text-ink-2">
              <span>本周期：{imageCounts(imageQuota.requests, imageQuota.images, imageQuota.unknown_requests)}</span>
              {imageQuota.partial && imageQuota.requests > 0 ? <Badge tone="warn">部分覆盖</Badge> : null}
            </div>
          ) : null}
          {imageQuota.historical_per_image != null ? (
            <div className="text-[11px] text-ink-3">
              历史单张均值：{percentagePoints(imageQuota.historical_per_image)} pp
              {imageQuota.cycles != null ? `（${formatCount(imageQuota.cycles)} 个周期）` : ""}
            </div>
          ) : null}
          {imageQuota.reason ? <div className="text-[11px] text-ink-3">{imageQuota.reason}</div> : null}
        </div>
      ) : null}

      {/* 文本容量反推卡 */}
      {capacity ? (
        capacity.status === "estimated" ? (
          <div className="space-y-2 rounded-control border border-rule bg-sunken/35 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-meta font-medium text-ink-2">窗口容量估算</span>
              <div className="flex flex-wrap items-center gap-1.5">
                {capacity.provisional ? <Badge tone="warn">初估 · 低可信度</Badge> : null}
                {capacity.retained ? <Badge tone="neutral">沿用本周期估计</Badge> : null}
              </div>
            </div>
            <div className="grid grid-cols-2 gap-2">
              <div className="rounded-control bg-panel p-2.5">
                <div className="text-[11px] text-ink-3">预计剩余</div>
                <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">
                  {formatCompact(remaining === 0 ? 0 : capacity.remaining_tokens)} Token
                </div>
                {leftCost != null ? (
                  <div className="text-[11px] font-mono text-ink-2">等效 {formatCost(leftCost)}</div>
                ) : capacity.retained ? (
                  <div className="text-[11px] text-ink-3">沿用值不估算金额</div>
                ) : null}
              </div>
              <div className="rounded-control bg-panel p-2.5">
                <div className="text-[11px] text-ink-3">整窗容量</div>
                <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">
                  {formatCompact(capacity.total_tokens)} Token
                </div>
                {totalCost != null ? (
                  <div className="text-[11px] font-mono text-ink-2">等效 {formatCost(totalCost)}</div>
                ) : !capacity.retained ? (
                  <div className="text-[11px] text-ink-3">用量或模型单价不全，不估算金额</div>
                ) : null}
              </div>
            </div>
            <div className="flex flex-wrap gap-1.5 text-[11px] text-ink-3">
              {capacity.samples != null ? <span className="rounded-chip bg-panel px-1.5 py-0.5">{capacity.samples} 个观测点</span> : null}
              {capacity.span_seconds != null ? <span className="rounded-chip bg-panel px-1.5 py-0.5">跨度 {Math.floor(capacity.span_seconds / 60)} 分钟</span> : null}
              {capacity.requests != null ? <span className="rounded-chip bg-panel px-1.5 py-0.5">{formatCount(capacity.requests)} 次请求</span> : null}
              {capacity.drop != null ? <span className="rounded-chip bg-panel px-1.5 py-0.5">下降 {percentagePoints(capacity.drop)} pp</span> : null}
              {capacity.retained && capacity.estimated_at ? (
                <span className="rounded-chip bg-panel px-1.5 py-0.5">估计于 {formatDateTime(capacity.estimated_at)}</span>
              ) : null}
            </div>
          </div>
        ) : (
          (() => {
            const gap = capacityGapDisplay(capacity);
            return (
              <div className="flex flex-col gap-1.5 rounded-control bg-sunken/50 px-3 py-2 text-meta">
                <div className="flex items-center justify-between gap-2">
                  <span className="inline-flex items-center gap-1.5 text-ink-3">
                    <AlertTriangle aria-hidden className="size-3.5 shrink-0 opacity-70" />
                    容量暂不可估
                  </span>
                  <span className="text-ink-2">{gap.label}</span>
                </div>
                {gap.progress !== undefined ? (
                  <div className="h-1 w-full overflow-hidden rounded-pill bg-rule" aria-hidden>
                    <div className="h-full rounded-pill bg-accent/70" style={{ width: `${gap.progress * 100}%` }} />
                  </div>
                ) : null}
              </div>
            );
          })()
        )
      ) : null}

      {/* 历史分析格 */}
      {analysis && (analysis.typical_tokens != null || analysis.mae != null || analysis.utilization != null) ? (
        <div className="grid grid-cols-3 gap-2 rounded-control border border-rule bg-sunken/30 p-2.5">
          {!image && analysis.typical_tokens != null ? (
            <div>
              <div className="text-[11px] text-ink-3">典型整窗容量</div>
              <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{formatCompact(analysis.typical_tokens)}</div>
              <div className="text-[10px] text-ink-3">
                {analysis.cycles != null ? `${analysis.cycles} 周期` : ""}
                {analysis.confidence ? ` · ${CONFIDENCE_LABELS[analysis.confidence].text}` : ""}
              </div>
            </div>
          ) : null}
          {analysis.mae != null ? (
            <div>
              <div className="text-[11px] text-ink-3">30m 预测误差</div>
              <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{percentagePoints(analysis.mae)} pp</div>
              <div className="text-[10px] text-ink-3">{analysis.backtests != null ? `${analysis.backtests} 次回测` : "平均绝对误差"}</div>
            </div>
          ) : null}
          {analysis.utilization != null ? (
            <div>
              <div className="text-[11px] text-ink-3">周期利用率</div>
              <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{percentagePoints(analysis.utilization)}%</div>
              <div className="text-[10px] text-ink-3">{analysis.utilization_cycles != null ? `${analysis.utilization_cycles} 周期` : "重置前已用"}</div>
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  );
});
