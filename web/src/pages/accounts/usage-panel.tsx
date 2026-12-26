// 结构化用量与账号池容量组件：用 KPI 网格 + Token 构成条 + 物理分离的 5h/7d 容量双卡，
// 取代旧版逐行 <p> 纯文本拼接；计价与不完整口径与 pricing.ts 保持逐字节一致。

import { memo } from "react";
import { Image as ImageIcon, AlertTriangle } from "lucide-react";
import { cn } from "@/lib/cn";
import { formatCompact, formatCount, formatPercent } from "@/lib/format";
import { estimateCost, formatCost, formatEstimate, isPartial, lookupPrice, type PriceIndex } from "@/lib/pricing";
import type { CPAAccount, CPAAccountInstance, CPAQuotaWindow, CPAUsage } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { staleForecast, useUsagePrices, windowCost } from "./quota-forecast";
import { displayWindows, imageCounts, isImageWindow, windowDurationKind } from "./shared";

export const USAGE_COLLECTION_LABELS: Record<NonNullable<CPAAccountInstance["usage_status"]>, { text: string; tone: "good" | "warn" | "critical" | "neutral" }> = {
  active: { text: "采集中", tone: "good" },
  warming: { text: "采集预热中", tone: "warn" },
  error: { text: "采集异常", tone: "critical" },
  unsupported: { text: "CPA 不支持采集", tone: "neutral" },
  disabled: { text: "采集未启用", tone: "neutral" },
  off: { text: "CPA 未开启用量统计", tone: "warn" },
};

export interface UsageSummaryResult {
  requests: number;
  failed: number;
  tokens: number;
  freshInput: number;
  cacheRead: number;
  cacheWrite: number;
  output: number;
  imageRequests: number;
  images: number | undefined;
  unknownImages: number;
  display: string;
  amount: number | null;
  unpriced: Set<string>;
  counted: boolean;
  priced: number;
  pricedFailed: number;
  missing: number;
  incomplete: boolean;
  partialBilling: boolean;
}

// 实测金额只合计有单价和用量的行；失败但有用量的请求也会计费。不能用聚合行数代替请求数。
export function summarizeUsage(records: CPAUsage[], prices?: PriceIndex | null): UsageSummaryResult {
  const unpriced = new Set<string>();
  let amount: number | null = null;
  let requests = 0;
  let failed = 0;
  let prompt = 0;
  let completion = 0;
  let cacheRead = 0;
  let cacheWrite = 0;
  let imageRequests = 0;
  let images: number | undefined;
  let unknownImages = 0;
  let priced = 0;
  let pricedFailed = 0;
  let missing = 0;
  let counted = true;
  let incomplete = false;
  let partialBilling = false;

  for (const record of records) {
    requests += record.requests;
    failed += record.failed;
    if (record.image_requests) {
      imageRequests += record.image_requests;
      if (record.images != null) images = (images ?? 0) + record.images;
      unknownImages += record.images == null ? record.image_requests : record.unknown_image_requests ?? 0;
    }
    let seen = 0;
    let missingRows = 0;
    for (const row of record.usage ?? []) {
      const count = row.billing?.requests ?? row.requests ?? 0;
      seen += count;
      prompt += row.prompt_tokens;
      completion += row.completion_tokens;
      cacheRead += row.cache_read_input_tokens;
      cacheWrite += row.cache_creation_input_tokens;
      if (!row.billing && (row.incomplete || row.prompt_tokens + row.completion_tokens <= 0)) {
        incomplete = true;
        missingRows += count;
        continue;
      }
      const entry = lookupPrice(prices, row.upstream_model_id);
      // 后端暂时没有价表时，不能把特殊档位按前端目录的标准价补算。
      const special = row.response_service_tier
        ? !["standard", "default"].includes(row.response_service_tier)
        : !["standard", "default", "auto", ""].includes(row.effective_service_tier || row.service_tier || "");
      const cost = !row.billing && special ? null : estimateCost(entry, row);
      if (cost == null) {
        if (prices && !entry) unpriced.add(row.upstream_model_id || "未知模型");
        else partialBilling = true;
        continue;
      }
      partialBilling ||= isPartial(row.billing);
      amount = (amount ?? 0) + cost;
      const complete = row.billing?.priced_requests ?? count;
      priced += complete;
      if (row.failed) pricedFailed += complete;
    }
    if (seen !== record.requests) counted = false;
    missing += record.missing_requests ?? (record.usage?.length ? missingRows : record.requests);
    incomplete ||= !!record.incomplete || (record.requests > 0 && !record.usage?.length);
  }
  incomplete ||= missing > 0;
  const display = formatEstimate(amount, incomplete || unpriced.size > 0 || partialBilling);
  const tokens = prompt + completion;
  const freshInput = Math.max(0, prompt - cacheRead - cacheWrite);

  return {
    requests,
    failed,
    tokens,
    freshInput,
    cacheRead,
    cacheWrite,
    output: completion,
    imageRequests,
    images,
    unknownImages,
    display,
    amount,
    unpriced,
    counted,
    priced,
    pricedFailed,
    missing,
    incomplete,
    partialBilling,
  };
}

export interface PoolCapacitySummary {
  kind: "5h" | "7d";
  label: "5 小时" | "7 天";
  covered: number;
  total: number;
  tokens: number;
  cost: number | null;
}

export function dedupeAccounts(accounts: CPAAccount[]): CPAAccount[] {
  const unique = new Map<string, CPAAccount>();
  accounts.forEach((a, idx) => {
    const id = String(a.auth_index ?? "").trim() || `__idx_${idx}`;
    if (!unique.has(id)) unique.set(id, a);
  });
  return [...unique.values()];
}

export function poolCapacityFor(
  accounts: CPAAccount[],
  now: number,
  prices: PriceIndex | null | undefined,
  kind: "5h" | "7d",
): PoolCapacitySummary {
  const rows = dedupeAccounts(accounts);
  let covered = 0;
  let tokens = 0;
  let cost: number | null = 0;
  for (const account of rows) {
    if (account.disabled) continue;
    const windows = displayWindows(account).filter((w: CPAQuotaWindow) =>
      !isImageWindow(w)
      && !w.group
      && windowDurationKind(w) === kind
      && w.forecast?.capacity?.status === "estimated"
      && !staleForecast(w, now, account.server_time_offset_ms),
    );
    // 同类出现多个估计时无法判断是否共享额度，不叠加也不任选一个。
    if (windows.length !== 1) continue;
    const w = windows[0];
    const cap = w.forecast?.capacity;
    if (cap?.remaining_tokens == null || cap.retained || cap.provisional || w.remaining == null || w.remaining < 0 || w.remaining > 1) continue;
    covered++;
    tokens += cap.remaining_tokens;
    const total = windowCost(prices, cap);
    cost = total == null || cost == null ? null : cost + total * w.remaining;
  }
  return {
    kind,
    label: kind === "5h" ? "5 小时" : "7 天",
    covered,
    total: rows.length,
    tokens,
    cost: covered ? cost : null,
  };
}

function TokenSplitBar({ freshInput, cacheRead, cacheWrite, output }: {
  freshInput: number;
  cacheRead: number;
  cacheWrite: number;
  output: number;
}) {
  const parts = [
    { id: "input", label: "输入", value: freshInput, color: "var(--series-1)" },
    { id: "cacheRead", label: "缓存读", value: cacheRead, color: "var(--series-3)" },
    { id: "cacheWrite", label: "缓存写", value: cacheWrite, color: "var(--series-4)" },
    { id: "output", label: "输出", value: output, color: "var(--series-2)" },
  ].filter((p) => p.value > 0);
  const total = parts.reduce((sum, p) => sum + p.value, 0);
  if (!total) return null;

  return (
    <div className="space-y-1.5">
      <div className="flex h-2 w-full overflow-hidden rounded-pill bg-sunken" role="img" aria-label="Token 构成分布">
        {parts.map((part) => (
          <div
            key={part.id}
            style={{ width: `${(part.value / total) * 100}%`, backgroundColor: part.color }}
            title={`${part.label} ${formatCompact(part.value)} (${Math.round((part.value / total) * 100)}%)`}
          />
        ))}
      </div>
      <div className="flex flex-wrap gap-x-3 gap-y-1 text-[11px] tabular-nums text-ink-3">
        {parts.map((part) => (
          <span key={part.id} className="inline-flex items-center gap-1">
            <span aria-hidden className="size-1.5 shrink-0 rounded-full" style={{ backgroundColor: part.color }} />
            <span>{part.label}</span>
            <span className="font-mono text-ink-2">{formatCompact(part.value)}</span>
          </span>
        ))}
      </div>
    </div>
  );
}

function ServiceTierUsage({ records }: { records: CPAUsage[] }) {
  const counts = new Map<string, number>();
  for (const record of records) {
    for (const row of record.usage ?? []) {
      if (!row.service_tier && !row.effective_service_tier && !row.response_service_tier) continue;
      const key = [row.service_tier, row.effective_service_tier, row.response_service_tier].map((v) => v || "—").join(" → ");
      counts.set(key, (counts.get(key) ?? 0) + (row.requests ?? row.billing?.requests ?? 0));
    }
  }
  if (!counts.size) return null;
  return (
    <details className="text-meta text-ink-2">
      <summary className="cursor-pointer font-medium">推理档位明细</summary>
      <div className="mt-2 space-y-1 border-t border-rule pt-2">
        <p className="text-[11px] text-ink-3">客户端 → 实发 → 上游返回（— 表示未指定或未上报）</p>
        {[...counts].map(([key, count]) => (
          <div key={key} className="flex items-center justify-between gap-2">
            <span className="font-mono text-[11px]">{key}</span>
            <span className="shrink-0 tabular-nums">{formatCount(count)} 次</span>
          </div>
        ))}
      </div>
    </details>
  );
}

export const UsagePeriodCard = memo(function UsagePeriodCard({
  title,
  accounts,
  period,
  prices,
  pool,
}: {
  title: string;
  accounts: CPAAccount[];
  period: "usage_today" | "usage_month";
  prices?: PriceIndex | null;
  pool?: boolean;
}) {
  const records = accounts.flatMap((a) => a[period] ?? []);
  if (!records.length) {
    return (
      <div className="rounded-panel border border-rule bg-sunken/35 p-3.5">
        <div className="flex items-center justify-between gap-2">
          <span className="text-meta font-semibold text-ink-2">{title}</span>
          <span className="text-[11px] text-ink-3">暂无采集数据</span>
        </div>
      </div>
    );
  }
  const summary = summarizeUsage(records, prices);
  const failRate = summary.requests > 0 ? formatPercent(summary.failed, summary.requests) : null;

  return (
    <div className="flex flex-col gap-3 rounded-panel border border-rule bg-panel p-3.5 tabular-nums">
      <div className="flex items-center justify-between gap-2">
        <span className="text-dense font-semibold text-ink">{title}</span>
        {pool ? (
          <Badge tone="neutral">覆盖 {records.length}/{accounts.length} 账号</Badge>
        ) : null}
      </div>

      <div className="grid grid-cols-3 gap-2 rounded-control bg-sunken/60 p-2.5">
        <div className="min-w-0">
          <div className="text-[11px] text-ink-3">执行次数</div>
          <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">{formatCount(summary.requests)}</div>
          <div className={cn("text-[11px]", summary.failed > 0 ? "text-warn-ink" : "text-ink-3")}>
            失败 {formatCount(summary.failed)}{summary.failed > 0 && failRate && failRate !== "-" ? ` (${failRate})` : ""}
          </div>
        </div>
        <div className="min-w-0">
          <div className="text-[11px] text-ink-3">Token</div>
          <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">
            {summary.tokens > 0 || !summary.requests ? formatCompact(summary.tokens) : "未知"}
          </div>
          <div className="text-[11px] text-ink-3">
            {summary.tokens > 0 && summary.cacheRead > 0
              ? `缓存读 ${formatCompact(summary.cacheRead)}`
              : "含输入与输出"}
          </div>
        </div>
        <div className="min-w-0">
          <div className="text-[11px] text-ink-3">等效 API</div>
          <div className="mt-0.5 font-mono text-[15px] font-semibold text-ink">{summary.display}</div>
          {summary.counted && summary.requests > 0 && (prices || summary.amount != null) ? (
            <div className="text-[11px] text-ink-3">
              已计价 {formatCount(summary.priced)}/{formatCount(summary.requests)}
              {summary.pricedFailed > 0 ? `（含失败 ${formatCount(summary.pricedFailed)}）` : ""}
            </div>
          ) : (
            <div className="text-[11px] text-ink-3">按目录估算</div>
          )}
        </div>
      </div>

      {summary.tokens > 0 ? (
        <TokenSplitBar
          freshInput={summary.freshInput}
          cacheRead={summary.cacheRead}
          cacheWrite={summary.cacheWrite}
          output={summary.output}
        />
      ) : null}

      {!pool ? <ServiceTierUsage records={records} /> : null}

      {summary.imageRequests > 0 ? (
        <div className="flex items-center gap-2 rounded-control border border-rule bg-sunken/40 px-2.5 py-1.5 text-meta text-ink-2">
          <ImageIcon aria-hidden className="size-3.5 shrink-0 text-ink-3" />
          <span>{imageCounts(summary.imageRequests, summary.images, summary.unknownImages)}</span>
        </div>
      ) : null}

      {(summary.unpriced.size > 0 || summary.incomplete || summary.partialBilling) ? (
        <div className="flex flex-wrap items-center gap-1.5 border-t border-rule pt-2 text-[11px]">
          {summary.partialBilling && <span className="text-warn-ink">部分请求缺少完整计价依据（如图像分类用量），仅计已知部分</span>}
          {summary.unpriced.size > 0 ? (
            <span className="inline-flex items-center gap-1 rounded-chip bg-warn-bg px-1.5 py-0.5 text-warn-ink">
              <AlertTriangle aria-hidden className="size-3 shrink-0" />
              缺少单价：{[...summary.unpriced].join("、")}
            </span>
          ) : null}
          {summary.incomplete ? (
            <span className="inline-flex items-center gap-1 rounded-chip bg-warn-bg px-1.5 py-0.5 text-warn-ink">
              {summary.missing ? `用量缺失 ${formatCount(summary.missing)} 次` : "用量不完整"}，仅计已知部分
            </span>
          ) : null}
        </div>
      ) : null}
    </div>
  );
});

export function PoolCapacityCards({
  accounts,
  now,
  prices,
}: {
  accounts: CPAAccount[];
  now: number;
  prices?: PriceIndex | null;
}) {
  const cap5h = poolCapacityFor(accounts, now, prices, "5h");
  const cap7d = poolCapacityFor(accounts, now, prices, "7d");
  const items = [cap5h, cap7d].filter((item) => item.covered > 0);
  if (!items.length) return null;

  return (
    <div className="grid gap-3 sm:grid-cols-2">
      {items.map((item) => {
        const ratio = item.total > 0 ? Math.min(1, item.covered / item.total) : 0;
        return (
          <div key={item.kind} className="rounded-panel border border-rule bg-panel p-3.5 tabular-nums">
            <div className="flex items-center justify-between gap-2">
              <span className="text-meta font-semibold text-ink">{item.label} 池预计剩余</span>
              <Badge tone="neutral">覆盖 {item.covered}/{item.total} 账号</Badge>
            </div>
            <div className="mt-2 flex items-baseline gap-3">
              <span className="font-mono text-[20px] font-semibold text-ink">{formatCompact(item.tokens)}</span>
              <span className="font-mono text-meta text-ink-3">Token</span>
              <span className="ml-auto font-mono text-dense font-semibold text-ink-2">
                等效 {formatCost(item.cost)}
              </span>
            </div>
            <div className="mt-2 h-1.5 w-full overflow-hidden rounded-pill bg-sunken" aria-hidden>
              <div className="h-full rounded-pill bg-accent/70" style={{ width: `${ratio * 100}%` }} />
            </div>
          </div>
        );
      })}
    </div>
  );
}

export function UsagePanel({
  accounts,
  now,
  status,
  pool = false,
  onEnableCollection,
}: {
  accounts: CPAAccount[];
  now?: number;
  status?: CPAAccountInstance["usage_status"];
  pool?: boolean;
  onEnableCollection?: () => void;
}) {
  const rows = pool ? dedupeAccounts(accounts) : accounts;
  const needPrices = rows.some((a) =>
    a.usage_today?.usage?.length
    || a.usage_month?.usage?.length
    || (now != null && displayWindows(a).some((w) => !isImageWindow(w) && w.forecast?.capacity?.status === "estimated")),
  );
  const prices = useUsagePrices(needPrices);
  const hasUsage = rows.some((a) => a.usage_today || a.usage_month);
  const hasCapacity = now != null && rows.some((a) =>
    displayWindows(a).some((w) => !isImageWindow(w) && w.forecast?.capacity?.status === "estimated"),
  );
  const statusMeta = status ? USAGE_COLLECTION_LABELS[status] : null;

  return (
    <div className="space-y-3">
      {statusMeta ? (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-panel border border-rule bg-sunken/50 px-3.5 py-2.5 text-meta">
          <div className="flex items-center gap-2">
            <span className="text-ink-2">逐账号用量采集</span>
            <Badge tone={statusMeta.tone} dot>{statusMeta.text}</Badge>
          </div>
          {status === "disabled" && onEnableCollection ? (
            <Button size="sm" variant="secondary" onClick={onEnableCollection}>前往配置开启</Button>
          ) : null}
        </div>
      ) : null}

      {hasUsage ? (
        <div className="grid gap-3 md:grid-cols-2">
          <UsagePeriodCard title="今日用量" accounts={rows} period="usage_today" prices={prices.data} pool={pool} />
          <UsagePeriodCard title="本月用量" accounts={rows} period="usage_month" prices={prices.data} pool={pool} />
        </div>
      ) : (
        <div className="rounded-panel border border-rule bg-sunken/35 px-4 py-6 text-center text-meta text-ink-3">
          {status === "disabled"
            ? "尚未开启逐账号用量采集，开启后可统计今日 / 本月请求与等效 API 价值。"
            : "当前暂无已采集的用量记录。"}
        </div>
      )}

      {pool && now != null && hasCapacity ? (
        <PoolCapacityCards accounts={rows} now={now} prices={prices.data} />
      ) : null}

      {(hasUsage || hasCapacity) ? (
        <p className="text-[11px] text-ink-3">
          按北京时间统计已采集时段；等效金额按原厂分组报价逐请求估算（≥ 为已知部分，— 为无法计价），非官方账单。
          {pool ? " 池剩余按全池去重统计，不含初估、沿用值与停用账号；5h 与 7d 窗口不可相加。" : ""}
          {prices.data?.error ? " 当前价格目录未更新，使用旧单价。" : ""}
        </p>
      ) : null}
    </div>
  );
}
