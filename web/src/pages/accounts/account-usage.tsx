import { memo } from "react";
import { formatCompact, formatCount } from "@/lib/format";
import { formatCost, type PriceIndex } from "@/lib/pricing";
import type { CPAAccount, CPAAccountInstance, CPAQuotaWindow } from "@/lib/types";
import { staleForecast, usageCost, useUsagePrices, windowCost } from "./quota-forecast";

const collection = {
  active: "采集中", warming: "采集预热中", error: "采集异常", unsupported: "CPA 不支持采集",
  disabled: "采集未启用", off: "CPA 未开启用量统计",
};

function UsagePeriod({ accounts, period, prices, pool }: {
  accounts: CPAAccount[]; period: "usage_today" | "usage_month"; prices?: PriceIndex | null; pool?: boolean;
}) {
  const records = accounts.flatMap((a) => a[period] ?? []);
  if (!records.length) return null;
  const requests = records.reduce((sum, r) => sum + r.requests, 0);
  const failed = records.reduce((sum, r) => sum + r.failed, 0);
  const usage = records.flatMap((r) => r.usage ?? []);
  const incomplete = records.some((r) => r.incomplete || (r.requests > 0 && !r.usage?.length));
  const cost = incomplete ? null : usageCost(prices, usage);
  const tokens = usage.reduce((sum, u) => sum + u.prompt_tokens + u.completion_tokens, 0);
  const read = usage.reduce((sum, u) => sum + u.cache_read_input_tokens, 0);
  const write = usage.reduce((sum, u) => sum + u.cache_creation_input_tokens, 0);
  return (
    <div className="space-y-0.5 rounded-control bg-sunken/50 p-2">
      <p className="text-ink-2">{period === "usage_today" ? "今日" : "本月"}{pool && ` · 覆盖 ${records.length}/${accounts.length} 个账号`}</p>
      <p>请求 {formatCount(requests)} 次 · 失败 {formatCount(failed)} 次</p>
      <p>{usage.length || !requests ? `${formatCompact(tokens)} Token` : "Token 未知"} · 等效 {formatCost(cost)}</p>
      {usage.length > 0 && <p>缓存读 {formatCompact(read)} · 写 {formatCompact(write)} Token</p>}
      {incomplete && <p className="text-warn-ink">用量不完整，仅显示已知数据</p>}
    </div>
  );
}

// primary / secondary 只是位置，不代表时长。仅使用明确的时间单位或归一化标签。
function duration(w: CPAQuotaWindow) {
  for (const field of [w.window, w.label]) {
    const name = field?.toLowerCase().replace(/[\s_-]/g, "");
    if (name && ["5h", "5小时", "5hour", "fivehour"].includes(name)) return "5 小时";
    if (name && ["7d", "7天", "weekly", "week", "7day", "sevenday"].includes(name)) return "7 天";
  }
}

function PoolCapacity({ accounts, now, prices, kind }: {
  accounts: CPAAccount[]; now: number; prices?: PriceIndex | null; kind: "5 小时" | "7 天";
}) {
  let covered = 0, tokens = 0, cost: number | null = 0;
  for (const account of accounts) {
    if (account.disabled) continue;
    const windows = (account.windows ?? []).filter((w) => !w.group && duration(w) === kind
      && w.forecast?.capacity?.status === "estimated" && !staleForecast(w, now, account.server_time_offset_ms));
    // 同类出现多个估计时无法判断是否共享额度，不叠加也不任选一个。
    if (windows.length !== 1) continue;
    const w = windows[0];
    const cap = w.forecast?.capacity;
    if (cap?.remaining_tokens == null || w.remaining == null || w.remaining < 0 || w.remaining > 1) continue;
    covered++;
    tokens += cap.remaining_tokens;
    const total = windowCost(prices, cap);
    cost = total == null || cost == null ? null : cost + total * w.remaining;
  }
  return covered ? <p>{kind}预计剩余 {formatCompact(tokens)} Token · 等效 {formatCost(cost)} · 覆盖 {covered}/{accounts.length} 个账号</p> : null;
}

function UsageDetails({ accounts, now }: { accounts: CPAAccount[]; now?: number }) {
  const prices = useUsagePrices(accounts.some((a) => a.usage_today?.usage?.length || a.usage_month?.usage?.length
    || (now != null && a.windows?.some((w) => w.forecast?.capacity?.status === "estimated"))));
  return (
    <div className="mt-2 space-y-1.5 tabular-nums">
      <div className={`grid gap-2 ${now != null ? "sm:grid-cols-2" : ""}`}>
        <UsagePeriod accounts={accounts} prices={prices.data} period="usage_today" pool={now != null} />
        <UsagePeriod accounts={accounts} prices={prices.data} period="usage_month" pool={now != null} />
      </div>
      {now != null && <>
        <PoolCapacity accounts={accounts} prices={prices.data} now={now} kind="5 小时" />
        <PoolCapacity accounts={accounts} prices={prices.data} now={now} kind="7 天" />
        <p>按全池统计，不受筛选影响。剩余量仅含可估算的启用账号，两个窗口不可相加。</p>
      </>}
      <p>按北京时间统计已采集时段，可能未覆盖全天或整月。等效金额按 API 单价估算，缺少价格或用量时显示 —。{prices.data?.error && "当前使用旧单价。"}</p>
    </div>
  );
}

export const AccountUsage = memo(function AccountUsage({ account }: { account: CPAAccount }) {
  if (!account.usage_today && !account.usage_month) return null;
  return <details className="text-meta text-ink-3">
    <summary className="w-fit cursor-pointer">账号用量 · 今日 / 本月</summary>
    <UsageDetails accounts={[account]} />
  </details>;
});

export function PoolUsage({ accounts, status, now }: {
  accounts: CPAAccount[]; status?: CPAAccountInstance["usage_status"]; now: number;
}) {
  const unique = new Map<string, CPAAccount>();
  for (const a of accounts) {
    const id = String(a.auth_index ?? "").trim();
    if (id && !unique.has(id)) unique.set(id, a);
  }
  const rows = [...unique.values()];
  const hasData = rows.some((a) => a.usage_today || a.usage_month || a.windows?.some((w) => w.forecast?.capacity?.status === "estimated"));
  if (!status && !hasData) return null;
  return (
    <details className="border-b border-rule px-4 py-2.5 text-meta text-ink-3">
      <summary className="w-fit cursor-pointer text-ink-2">账号池用量与容量{status && ` · ${collection[status]}`}</summary>
      {hasData ? <UsageDetails accounts={rows} now={now} /> : (
        <p className="mt-1">{status === "disabled" ? "在「管理实例」中开启逐账号用量采集。" : "暂无可汇总的数据。"}</p>
      )}
    </details>
  );
}
