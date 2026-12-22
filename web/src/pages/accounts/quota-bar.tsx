// 精密额度轨道条（QuotaBar）：把原先嵌套 ChartFrame + 大段纯文本的窗口读数，
// 收敛为单行可扫视的工业调度台仪表条；预测与容量仅在有明确信号时呈微标，细节收进悬停卡与 L3 抽屉。

import { memo } from "react";
import { AlertTriangle, Clock, Image as ImageIcon, MessageSquare } from "lucide-react";
import { cn } from "@/lib/cn";
import { formatClock, formatCompact, formatCount, formatDateTime } from "@/lib/format";
import { formatCost, type PriceIndex } from "@/lib/pricing";
import type { CPAQuotaWindow, QuotaForecast } from "@/lib/types";
import { Tooltip } from "@/components/ui/Tooltip";
import { percentagePoints, staleForecast, windowCost } from "./quota-forecast";
import {
  clampPercent,
  compactCountdown,
  displayWindows,
  isImageWindow,
  quotaTone,
  thresholdForWindow,
  verboseCountdown,
  windowShortLabel,
} from "./shared";

const TONE_COLOR = {
  good: "var(--good)",
  warn: "var(--warn)",
  critical: "var(--critical)",
} as const;

const TONE_TEXT = {
  good: "text-ink",
  warn: "text-warn-ink",
  critical: "text-critical-ink",
} as const;

// 巡检间隔不一定相等。横轴按实际时间，纵轴固定 0–100%，避免放大小幅波动。
export function MiniTrendSvg({
  trend,
  width = 48,
  height = 16,
  tone = "neutral",
  className,
}: {
  trend: QuotaForecast["trend"];
  width?: number;
  height?: number;
  tone?: "good" | "warn" | "critical" | "neutral";
  className?: string;
}) {
  if (!trend?.length) return null;
  const points = trend
    .map(({ at, remaining }) => ({ time: Date.parse(at), remaining }))
    .filter(({ time, remaining }) => Number.isFinite(time) && Number.isFinite(remaining) && remaining >= 0 && remaining <= 1)
    .sort((a, b) => a.time - b.time);
  const first = points[0];
  const last = points.at(-1);
  if (!first || !last || first.time === last.time) return null;
  const span = last.time - first.time;
  const padY = 2;
  const innerH = height - padY * 2;
  const coords = points.map(({ time, remaining }) => `${((time - first.time) / span) * width},${padY + (1 - remaining) * innerH}`);
  const stroke = tone === "neutral" ? "currentColor" : TONE_COLOR[tone];
  const label = `剩余额度趋势：${formatDateTime(new Date(first.time))} ${(first.remaining * 100).toFixed(1)}% → ${formatDateTime(new Date(last.time))} ${(last.remaining * 100).toFixed(1)}%`;
  return (
    <svg
      role="img"
      aria-label={label}
      viewBox={`0 0 ${width} ${height}`}
      style={{ width, height }}
      className={cn("shrink-0 text-ink-3", className)}
    >
      <title>{label}</title>
      <path d={`M0 ${padY}H${width} M0 ${height - padY}H${width}`} stroke="currentColor" opacity="0.14" strokeWidth="1" />
      <polyline points={coords.join(" ")} fill="none" stroke={stroke} strokeWidth="1.5" strokeLinejoin="round" strokeLinecap="round" />
    </svg>
  );
}

export interface QuotaBarProps {
  window: CPAQuotaWindow;
  now: number;
  offset?: number;
  threshold?: number;
  prices?: PriceIndex | null;
  /** 紧凑模式用于表格行与紧凑卡片，省略次要副文。 */
  compact?: boolean;
  /** 窄容器（如多列卡片）收起迷你趋势图，避免右侧越界。 */
  narrow?: boolean;
  /** 是否在左侧标签内带上 group 前缀。 */
  showGroup?: boolean;
  className?: string;
}

export const QuotaBar = memo(function QuotaBar({
  window: win,
  now,
  offset = 0,
  threshold,
  prices,
  compact = false,
  narrow = false,
  showGroup = false,
  className,
}: QuotaBarProps) {
  const remaining = clampPercent(win.remaining);
  const pct = Math.floor(remaining * 100 + 1e-9);
  const tone = quotaTone(remaining);
  const color = TONE_COLOR[tone];
  const image = isImageWindow(win);
  const shortLabel = windowShortLabel(win);
  const labelText = showGroup && win.group?.trim() ? `${win.group.trim()} · ${shortLabel}` : shortLabel;
  const resetCompact = compactCountdown(win, offset, now);
  const resetVerbose = verboseCountdown(win, offset, now);
  const stale = Boolean((win.forecast || win.image_quota) && staleForecast(win, now, offset));
  const forecast = win.forecast;
  const capacity = !image && !stale && forecast?.capacity?.status === "estimated" ? forecast.capacity : null;
  const imageQuota = image && !stale ? win.image_quota : null;
  const hasThreshold = threshold != null && threshold > 0 && threshold < 1;
  const belowThreshold = hasThreshold && remaining <= threshold;

  // 容量微标：仅在已估出时展示精简数字；缺样本不在此层制造噪音。
  let capacityPill: string | null = null;
  if (imageQuota?.remaining_images != null) {
    capacityPill = `~${formatCount(imageQuota.remaining_images)} 张`;
  } else if (capacity && capacity.remaining_tokens != null) {
    const tokens = formatCompact(remaining === 0 ? 0 : capacity.remaining_tokens);
    const totalCost = !capacity.retained ? windowCost(prices, capacity) : null;
    const leftCost = totalCost != null && remaining >= 0 && remaining <= 1 ? totalCost * remaining : null;
    capacityPill = leftCost != null ? `~${tokens} · ${formatCost(leftCost)}` : `~${tokens}`;
  }

  // 预测微标：仅表达高价值状态（耗尽、提前耗尽预警、过期）；warming/idle/unknown 留白降噪。
  let forecastChip: { text: string; tone: "warn" | "critical" | "good" | "muted" } | null = null;
  if (stale) {
    forecastChip = { text: "读数过期", tone: "muted" };
  } else if (forecast?.status === "early") {
    const at = forecast.exhaust_at ? formatClock(forecast.exhaust_at) : "";
    forecastChip = { text: at && at !== "-" ? `${at} 耗尽` : "提前耗尽", tone: "warn" };
  } else if (forecast?.status === "exhausted" || win.status === "rejected") {
    forecastChip = { text: "已耗尽", tone: "critical" };
  } else if (!compact && forecast?.status === "sustainable") {
    forecastChip = { text: "可撑至重置", tone: "good" };
  }

  // L2 悬停微卡：结构化 2–4 行，给足判断依据但不污染主屏。
  const rate = percentagePoints(forecast?.rate_per_hour);
  const budget = percentagePoints(forecast?.budget_per_hour);
  const tooltipContent = (
    <div className="space-y-1 text-[11px] tabular-nums">
      <div className="flex items-center justify-between gap-3 font-medium text-ink">
        <span>{image ? "生图" : win.resource === "text" ? "文本" : ""} {win.label || win.window || shortLabel}</span>
        <span className={TONE_TEXT[tone]}>剩余 {pct}%</span>
      </div>
      {resetVerbose ? <div className="text-ink-2">{resetVerbose}</div> : null}
      {hasThreshold ? (
        <div className={belowThreshold ? "text-warn-ink" : "text-ink-3"}>
          提前冻结底限：{Math.round(threshold * 1000) / 10}%{belowThreshold ? "（已触发底限）" : ""}
        </div>
      ) : null}
      {!stale && (rate !== null || budget !== null) && forecast?.status !== "exhausted" ? (
        <div className="text-ink-2">
          {[rate !== null && `消耗 ${rate}`, budget !== null && `预算 ${budget}`].filter(Boolean).join(" · ")} 个百分点/小时
        </div>
      ) : null}
      <div className="text-ink-3">
        来源：{win.source === "passive" ? "CPA 采集" : "现场查询"}
        {win.description ? ` · ${win.description}` : ""}
      </div>
    </div>
  );

  return (
    <Tooltip content={tooltipContent}>
      <div
        data-tone={tone}
        className={cn(
          "group/bar flex min-w-0 items-center gap-1.5 overflow-hidden text-meta tabular-nums sm:gap-2",
          compact ? "min-h-6" : "min-h-7",
          className,
        )}
      >
        <span className="flex w-[54px] shrink-0 items-center gap-1 truncate font-mono text-[11px] text-ink-2 sm:w-[60px]" title={win.label || labelText}>
          {image ? (
            <ImageIcon aria-hidden className="size-3 shrink-0 text-ink-3" />
          ) : win.resource === "text" ? (
            <MessageSquare aria-hidden className="size-3 shrink-0 text-ink-3" />
          ) : null}
          <span className="truncate">{labelText}</span>
        </span>

        <div
          role="meter"
          aria-valuemin={0}
          aria-valuemax={1}
          aria-valuenow={Number(remaining.toFixed(4))}
          aria-label={`${labelText} 剩余额度 ${pct}%`}
          className="relative h-1.5 min-w-[56px] flex-1 rounded-pill"
          style={{ backgroundColor: `color-mix(in srgb, ${color} 16%, transparent)` }}
        >
          <div
            className="h-full rounded-pill transition-[width] duration-200"
            style={{ width: `${remaining * 100}%`, backgroundColor: color }}
          />
          {hasThreshold ? (
            <span
              aria-hidden
              className={cn(
                "pointer-events-none absolute -top-0.5 h-2.5 w-[1.5px] rounded-full",
                belowThreshold ? "bg-warn" : "bg-ink-2/65",
              )}
              style={{ left: `${threshold * 100}%` }}
            />
          ) : null}
        </div>

        <span className={cn("w-9 shrink-0 text-right font-mono text-[12px] font-semibold", TONE_TEXT[tone])}>
          {pct}%
        </span>

        {resetCompact ? (
          <span className="inline-flex w-[56px] shrink-0 items-center gap-0.5 font-mono text-[11px] text-ink-3">
            <Clock aria-hidden className="size-2.5 shrink-0 opacity-70" />
            <span className="truncate">{resetCompact}</span>
          </span>
        ) : !compact ? (
          <span className="w-[56px] shrink-0 font-mono text-[11px] text-ink-3">—</span>
        ) : null}

        {forecastChip ? (
          <span
            className={cn(
              "inline-flex shrink-0 items-center gap-0.5 rounded-chip px-1.5 py-0.5 text-[10px] font-medium leading-none",
              forecastChip.tone === "warn" && "bg-warn-bg text-warn-ink",
              forecastChip.tone === "critical" && "bg-critical-bg text-critical-ink",
              forecastChip.tone === "good" && "bg-good-bg text-good-ink",
              forecastChip.tone === "muted" && "bg-sunken text-ink-3",
            )}
          >
            {forecastChip.tone === "warn" ? <AlertTriangle aria-hidden className="size-2.5" /> : null}
            {forecastChip.text}
          </span>
        ) : null}

        {capacityPill && !narrow ? (
          <span className="hidden max-w-[116px] shrink-0 items-center gap-1 truncate font-mono text-[11px] text-ink-2 sm:inline-flex">
            {capacity?.provisional ? <span className="rounded-chip bg-warn-bg px-1 text-[10px] text-warn-ink">初估</span> : null}
            <span className="truncate">{capacityPill}</span>
          </span>
        ) : null}

        {!narrow && !stale && forecast?.trend?.length ? (
          <MiniTrendSvg
            trend={forecast.trend}
            width={40}
            height={14}
            tone={tone}
            className="hidden xl:block"
          />
        ) : null}
      </div>
    </Tooltip>
  );
});

export function QuotaBarList({
  account,
  now,
  offset = 0,
  thresholds,
  prices,
  compact = true,
  narrow = false,
  maxRows,
  emptyLabel,
}: {
  account: { windows?: CPAQuotaWindow[]; display_windows?: CPAQuotaWindow[]; quota_error?: string; supports_quota?: boolean };
  now: number;
  offset?: number;
  thresholds?: { enabled: boolean; fiveHour: number; sevenDay: number };
  prices?: PriceIndex | null;
  compact?: boolean;
  narrow?: boolean;
  maxRows?: number;
  emptyLabel?: string;
}) {
  const windows = displayWindows(account);
  if (!windows.length) {
    return (
      <span className="text-meta text-ink-3">
        {emptyLabel ?? (account.quota_error ? "额度读取失败" : account.supports_quota ? "暂无可读额度" : "无额度信号")}
      </span>
    );
  }
  const hasGroups = windows.some((w) => Boolean(w.group?.trim()));
  const shown = maxRows && windows.length > maxRows ? windows.slice(0, maxRows) : windows;
  const hiddenCount = windows.length - shown.length;

  return (
    <div className="space-y-1">
      {shown.map((win, index) => (
        <QuotaBar
          key={`${win.key ?? win.window ?? index}-${win.group ?? ""}-${win.resource ?? ""}`}
          window={win}
          now={now}
          offset={offset}
          threshold={thresholdForWindow(win, thresholds)}
          prices={prices}
          compact={compact}
          narrow={narrow}
          showGroup={hasGroups}
        />
      ))}
      {hiddenCount > 0 ? (
        <div className="text-[11px] text-ink-3">+{hiddenCount} 个窗口 · 点击查看详情</div>
      ) : null}
    </div>
  );
}
