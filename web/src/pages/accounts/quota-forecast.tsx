// 额度预测与容量估算的纯计算与价格读取钩子；展示组件位于 quota-bar.tsx 与 quota-forecast-detail.tsx。

import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { estimateCost, isPartial, loadPricing, lookupPrice, type PriceIndex } from "@/lib/pricing";
import { queryKeys } from "@/lib/query-keys";
import type { CPAQuotaWindow, QuotaCapacity } from "@/lib/types";
import { isImageWindow } from "./shared";

export function percentagePoints(value?: number) {
  if (value == null || !Number.isFinite(value) || value < 0) return null;
  if (value > 0 && value < 0.0001) return "<0.01";
  return (value * 100).toLocaleString("zh-CN", { maximumFractionDigits: 2 });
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

// usage 是观测段内实际用量；漏算任一模型，反推整窗时会放大低估误差。
function usageCost(index: PriceIndex | null | undefined, usage: QuotaCapacity["usage"]) {
  if (!usage?.length) return null;
  let cost = 0;
  for (const row of usage) {
    const amount = estimateCost(lookupPrice(index, row.upstream_model_id), row);
    if (amount == null || isPartial(row.billing)) return null;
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
