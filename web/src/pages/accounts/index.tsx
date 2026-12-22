// 账号是看板的展示单位；实例运维、凭据接入与账号池汇总归订阅管理。
import { useRef, useState } from "react";
import { navigate, useRoute, setParams } from "@/app/router";
import { canUse, clampPercent, displayWindows, isImageWindow, lowestRemaining, needsAttention, statusBadge, findAccountPolicy, PolicyBadge, useAccountReport } from "./shared";
import { ProviderKeyCard } from "./provider-key-card";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api";
import { errorText, formatCount, formatDateTime, formatPercent } from "@/lib/format";
import {
  freezeLookupKey,
  freezeReasonText,
  freezeResetCountdown,
  freezeTriggerText,
} from "@/lib/quota-freeze";
import { MoreHorizontal } from "lucide-react";
import type {
  CPAAccount,
  CPAAccountInstance,
  CPAResetCreditsInfo,
  CPAResetCreditsResponse,
  CPASubscription,
  CPAQuotaWindow,
  QuotaFreeze,
  QuotaFreezePolicy,
} from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button, IconButton } from "@/components/ui/Button";
import { DropdownMenu, DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/DropdownMenu";
import { Empty } from "@/components/ui/Empty";
import { Input } from "@/components/ui/Input";
import { MetricCell, MetricStrip } from "@/components/ui/MetricStrip";
import { PageHeader } from "@/components/ui/PageHeader";
import { Panel } from "@/components/ui/Panel";
import { Segmented } from "@/components/ui/Segmented";
import { Skeleton } from "@/components/ui/Skeleton";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { Meter } from "@/components/charts";
import { QuotaForecastRow } from "./quota-forecast";
import { AccountUsage } from "./account-usage";
import { QuotaFreezeConfigSheet } from "./quota-freeze-config";
import { QuotaFreezePolicySheet } from "./quota-freeze-policy";
import { CPAAccountConfigSheet } from "./cpa-account-config";
type StatusFilter = "all" | "usable" | "attention";
interface PolicyTarget {
  scope: QuotaFreezePolicy["scope"];
  target: string;
  title: string;
}

interface AccountConfigTarget {
  instance: CPAAccountInstance;
  account: CPAAccount;
}

const STATUS_FILTERS: Array<{ value: StatusFilter; label: string }> = [
  { value: "all", label: "全部" },
  { value: "usable", label: "可用" },
  { value: "attention", label: "需处理" },
];

function quotaTone(remaining: number): "critical" | "warn" | "good" {
  if (remaining <= 0.05) return "critical";
  if (remaining <= 0.2) return "warn";
  return "good";
}

function formatMetric(metric: { value?: number | string; unit?: string }): string {
  const value = Number(metric.value);
  const text = Number.isFinite(value) ? String(Math.round(value * 100) / 100) : String(metric.value ?? "");
  return [text, metric.unit].filter(Boolean).join(" ");
}

function countdown(window: CPAQuotaWindow, offsetMs: number, now: number): string {
  if (!window.reset_at) return "";
  const at = Date.parse(window.reset_at);
  if (!Number.isFinite(at)) return "";
  const remaining = at - (Number(offsetMs) || 0) - now;
  if (remaining <= 0) return "即将重置";
  const minutes = Math.round(remaining / 60000);
  if (minutes < 60) return `${minutes} 分钟后重置`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours} 小时 ${minutes % 60} 分钟后重置`;
  return `${Math.floor(hours / 24)} 天 ${hours % 24} 小时后重置`;
}

function quotaTitle(window: CPAQuotaWindow, offsetMs: number, now: number): string {
  return [
    window.source === "passive" ? "CPA 采集" : "现场查询",
    window.status === "rejected" ? "已用尽" : null,
    countdown(window, offsetMs, now),
    window.description || null,
  ].filter(Boolean).join("\n");
}

function quotaHint(account: CPAAccount): string {
  if (!account.quota_error) {
    return account.supports_quota ? "对端没有可读的额度" : "上游未提供额度信号";
  }
  if (account.quota_error.includes("501")) return "对端没有额度提供者（未装额度插件，也没配 quota_probe）";
  return account.quota_error;
}

function nearestExpiry(info: CPAResetCreditsInfo): string {
  const values = (info.credits ?? [])
    .map((credit) => (credit.expires_at ? Date.parse(credit.expires_at) : NaN))
    .filter((value) => Number.isFinite(value));
  if (!values.length) return "无到期时间";
  return `最近 ${formatDateTime(new Date(Math.min(...values)).toISOString())} 过期`;
}

function resetInfoFor(
  data: CPAResetCreditsResponse | null,
  instance: CPAAccountInstance,
  account: CPAAccount,
): CPAResetCreditsInfo | null {
  if (!data) return null;
  const instanceEntry = (data.instances ?? []).find((entry) =>
    entry.id === instance.id || (entry.label && entry.label === instance.label));
  if (!instanceEntry) return null;
  const authIndex = account.auth_index === undefined || account.auth_index === null
    ? "" : String(account.auth_index);
  const accountEntry = (instanceEntry.accounts ?? []).find((entry) => {
    if (String(entry.auth_index ?? "") !== authIndex) return false;
    if (account.provider && entry.provider && entry.provider !== account.provider) return false;
    return true;
  });
  return accountEntry?.reset_credits ?? null;
}

function QuotaSection({ account, now }: { account: CPAAccount; now: number }) {
  const windows = displayWindows(account);
  const offset = Number(account.server_time_offset_ms) || 0;
  const groups = new Map<string, CPAQuotaWindow[]>();
  for (const window of windows) {
    const resource = isImageWindow(window) ? "生图额度" : window.resource === "text" ? "文本额度" : "";
    const name = [resource, window.group?.trim()].filter(Boolean).join(" · ");
    if (!groups.has(name)) groups.set(name, []);
    groups.get(name)!.push(window);
  }
  // display_windows 已选取每档最新快照。同档的逐模型副本不再另画趋势，也不按名称猜资源。
  const byModel = Object.entries(account.model_quotas ?? {}).flatMap(([model, value]) => {
    const unique = (value.windows ?? []).filter(w => !account.display_windows?.some(d =>
      !!w.key && d.key === w.key && d.window_minutes === w.window_minutes && (d.group ?? "") === (w.group ?? "")
      && (w.resource ? d.resource === w.resource : d.observed_at === w.observed_at && d.reset_at === w.reset_at && d.remaining === w.remaining)));
    return unique.length ? [{ model, windows: unique }] : [];
  });
  return (
    <div className="space-y-2">
      <div className="text-meta font-medium text-ink-2">剩余额度</div>
      {!windows.length ? (
        <p className="rounded-control bg-sunken px-2 py-1.5 text-meta text-ink-3">{quotaHint(account)}</p>
      ) : Array.from(groups, ([name, entries]) => {
        const minimum = Math.min(...entries.map((window) => clampPercent(window.remaining)));
        return (
          <div key={name} className="space-y-1.5">
            {name ? (
              <div className="flex items-center justify-between gap-2">
                <span className="text-meta font-medium text-ink-2">{name}</span>
                <Badge tone={minimum <= 0.05 ? "critical" : minimum <= 0.2 ? "warn" : "good"}>
                  {minimum === 0 ? "额度耗尽" : minimum <= 0.2 ? `告警 ${Math.round(minimum * 100)}%` : `充裕 ${Math.round(minimum * 100)}%`}
                </Badge>
              </div>
            ) : null}
            <div className={entries.length > 1 ? "grid gap-2 sm:grid-cols-2" : "grid gap-2"}>
              {entries.map((window, index) => {
                const remaining = clampPercent(window.remaining);
                const tone = quotaTone(remaining);
                const label = window.label || window.window || "额度";
                return (
                  <div key={`${window.key ?? label}-${index}`} data-tone={tone} title={quotaTitle(window, offset, now)}>
                    <Meter
                      value={remaining}
                      label={`${label} 剩余额度`}
                      hint={countdown(window, offset, now) || (window.source === "passive" ? "CPA 采集" : "现场查询")}
                      tone={tone}
                      ariaLabel={[name, `${label} 剩余额度`].filter(Boolean).join(" · ")}
                      format={(value) => `${Math.floor(value * 100 + 1e-9)}%`}
                    />
                    <QuotaForecastRow window={window} now={now} offset={offset} />
                  </div>
                );
              })}
            </div>
          </div>
        );
      })}
      {account.quota_error && windows.length ? (
        <p className="rounded-control bg-sunken px-2 py-1.5 text-meta text-ink-3">{quotaHint(account)}</p>
      ) : null}
      {(account.summary ?? []).length ? (
        <div className="flex flex-wrap gap-1">
          {(account.summary ?? []).map((metric, index) => (
            <Badge key={`${metric.key ?? metric.label ?? index}`} tone="neutral">
              {metric.label || metric.key} {formatMetric(metric)}
            </Badge>
          ))}
        </div>
      ) : null}
      {byModel.length ? (
        <details className="text-meta text-ink-3">
          <summary className="cursor-pointer">逐模型额度 · {byModel.length} 个模型</summary>
          <div className="mt-1 space-y-2">
            {byModel.map(({ model, windows }) => (
              <div key={model}>
                <div className="font-mono text-[11px]">{model}</div>
                <div className="mt-1 grid gap-2 sm:grid-cols-2">
                  {windows.map((window, index) => {
                    const remaining = clampPercent(window.remaining);
                    return (
                      <div key={`${model}-${window.key ?? index}`} title={quotaTitle(window, 0, now)}>
                        <Meter
                          value={remaining}
                          label={`${model} ${window.label || window.window || "额度"}`}
                          tone={quotaTone(remaining)}
                          format={(v) => `${Math.floor(v * 100 + 1e-9)}%`}
                        />
                        <QuotaForecastRow window={window} now={now} />
                      </div>
                    );
                  })}
                </div>
              </div>
            ))}
          </div>
        </details>
      ) : null}
    </div>
  );
}

// 最近调用分布来自 CPA 随 auth-files 一起回的十分钟桶，不额外发请求；默认收在诊断信息里。
function RecentBars({ buckets }: { buckets: CPAAccount["recent_requests"] }) {
  const list = buckets ?? [];
  if (!list.length) return null;
  // 不筛掉空桶：时间片必须等距，否则一次静默的间隔会让相邻柱看起来更密。
  const peak = Math.max(...list.map((bucket) => (Number(bucket.success) || 0) + (Number(bucket.failed) || 0)), 1);
  return (
    <div className="space-y-1">
      <div className="font-sans">最近调用（{list.length} 个 10 分钟桶）</div>
      <div className="flex h-5 items-end gap-1" aria-label="最近调用分布">
        {list.map((bucket, index) => {
          const success = Number(bucket.success) || 0;
          const failed = Number(bucket.failed) || 0;
          const height = Math.max(3, Math.round(((success + failed) / peak) * 18));
          const tone = failed ? "bg-critical" : success ? "bg-accent" : "bg-rule-strong";
          return (
            <div
              key={`${bucket.time ?? index}-${index}`}
              className={`w-1.5 rounded-[2px] ${tone}`}
              style={{ height }}
              title={`${bucket.time ?? `第 ${index + 1} 个桶`}：成功 ${success} / 失败 ${failed}`}
            />
          );
        })}
      </div>
    </div>
  );
}

interface SubscriptionCardProps {
  entry: CPASubscription;
  /** 页面级 useNow 的当前时刻，让倒计时随时间前进。 */
  now: number;
  /** 解冻处理器；null 表示当前不可解冻（只显示冻结信息）。 */
  releasingFreeze: ((freeze: QuotaFreeze) => void) | null;
  /** 正在解冻的 Key（freezeLookupKey 结果），用于只给被点的那把按钮上 loading。 */
  releasingKey: string | null;
  onConfigurePolicy: (() => void) | null;
  policy?: QuotaFreezePolicy;
  policyAvailable: boolean;
}

function SubscriptionCard({
  entry,
  now,
  releasingFreeze,
  releasingKey,
  onConfigurePolicy,
  policy,
  policyAvailable,
}: SubscriptionCardProps) {
  const windows = entry.windows ?? [];
  const freeze = entry.freeze;
  const freezeId = freeze ? freezeLookupKey(freeze.provider_id, freeze.key_name) : "";
  const canRelease = Boolean(freeze?.provider_id && freeze?.key_name && releasingFreeze);
  const freezeCountdown = freeze ? freezeResetCountdown(freeze, now) : "";
  const threshold = freeze?.trigger === "threshold";
  return (
    <Panel
      title={entry.vendor || entry.kind || entry.id || "订阅"}
      description={[entry.key_name ? `${entry.provider_id} · ${entry.key_name}` : entry.provider_id, entry.account ? `账号 ${entry.account}` : null, entry.plan || entry.tier_id ? `档位 ${[entry.plan, entry.tier_id].filter(Boolean).join(" / ")}` : null].filter(Boolean).join(" · ")}
      toolbar={(
        <div className="flex flex-wrap items-center gap-2">
          {freeze ? <Badge tone={threshold ? "warn" : "critical"} dot>{freezeTriggerText(freeze)}</Badge> : null}
          <Badge tone="neutral">直接订阅</Badge>
          <PolicyBadge policy={policy} available={policyAvailable} />
          <Button
            size="sm"
            variant="secondary"
            disabled={!onConfigurePolicy}
            onClick={() => onConfigurePolicy?.()}
          >
            冻结规则
          </Button>
          {entry.provider_id && <Button size="sm" onClick={() => navigate("providers", { id: entry.provider_id })}>管理 Key</Button>}
        </div>
      )}
    >
      {freeze ? (
        <Banner
          tone={threshold ? "warn" : "critical"}
          className="mb-2"
          title={threshold ? "此 Key 已被提前冻结" : "此 Key 已被自动冻结"}
          action={canRelease && freeze ? (
            <Button
              size="sm"
              variant="secondary"
              loading={releasingKey === freezeId}
              onClick={() => releasingFreeze?.(freeze)}
            >
              解除冻结
            </Button>
          ) : null}
        >
          <div className="space-y-0.5">
            <p>{freezeReasonText(freeze)}</p>
            {freezeCountdown ? <p>{freezeCountdown}</p> : null}
          </div>
        </Banner>
      ) : null}
      {entry.ok === false || entry.error ? <Banner tone="critical">{entry.error || "读取失败"}</Banner> : windows.length ? (
        <div className="grid gap-2">
          {windows.map((window, index) => {
            const remaining = clampPercent(window.remaining);
            return (
              <div key={`${window.key ?? index}`} title={quotaTitle(window, 0, now)}>
                <Meter
                  value={remaining}
                  label={`${window.label || window.window || "额度"} 剩余额度`}
                  hint={countdown(window, 0, now) || "上游返回的剩余额度"}
                  tone={quotaTone(remaining)}
                  format={(value) => `${Math.floor(value * 100 + 1e-9)}%`}
                />
                <QuotaForecastRow window={window} now={now} />
              </div>
            );
          })}
        </div>
      ) : <Banner tone="info">上游这次没回可读的额度窗口{entry.status ? `，状态 ${entry.status}` : ""}{entry.plan ? `，档位 ${entry.plan}` : ""}。</Banner>}
      {(entry.summary ?? []).length ? (
        <div className="mt-2 flex flex-wrap gap-1">
          {(entry.summary ?? []).map((metric, index) => <Badge key={`${metric.key ?? index}`} tone="neutral">{metric.label || metric.key} {formatMetric(metric)}</Badge>)}
        </div>
      ) : null}
      {entry.signals && Object.keys(entry.signals).length ? (
        <details className="mt-2 text-meta text-ink-3">
          <summary className="cursor-pointer">原始信号 · {Object.keys(entry.signals).length} 项</summary>
          <div className="mt-1 space-y-0.5 font-mono text-[11px]">
            {Object.entries(entry.signals).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => (
              <div key={name}>{name}: {String(value)}</div>
            ))}
          </div>
        </details>
      ) : null}
    </Panel>
  );
}

export default function AccountsPage() {
  const confirm = useConfirm();
  const { accountsQuery, report, policies, policyAvailable, freezes, now, releasing, releaseFreeze } = useAccountReport();
  const route = useRoute();
  const instanceID = route.params.get("instance") || "";
  const accountID = instanceID ? route.params.get("account") : null;
  function clearTarget() {
    if (instanceID) setParams(p => { p.delete("instance"); p.delete("account"); });
  }
  const [source, setSource] = useState("all");
  const [keyword, setKeyword] = useState("");
  const [statusFilter, setStatusFilter] = useState<StatusFilter>("all");
  const searchRef = useRef<HTMLInputElement>(null);
  const [resetData, setResetData] = useState<CPAResetCreditsResponse | null>(null);
  const [resetHidden, setResetHidden] = useState(false);
  const [resetLoading, setResetLoading] = useState(false);
  const [resetError, setResetError] = useState("");
  const [configOpen, setConfigOpen] = useState(false);
  const [policyTarget, setPolicyTarget] = useState<PolicyTarget | null>(null);
  const [accountConfigTarget, setAccountConfigTarget] = useState<AccountConfigTarget | null>(null);
  const [accountAction, setAccountAction] = useState("");
  const instances = report?.instances ?? [];
  const subscriptions = report?.subscriptions ?? [];
  function openPolicy(scope: QuotaFreezePolicy["scope"], target: string, title: string) {
    if (!target) return;
    setPolicyTarget({ scope, target, title });
  }
  const guard = report?.guard;
  const keys = report?.provider_keys ?? [];
  const readableInstances = instances.filter(i => i.ok !== false);
  const accounts = readableInstances.flatMap(instance => (instance.accounts ?? []).map(account => ({ instance, account })));
  const directOK = (e: CPASubscription) => e.ok !== false && !e.error && !e.freeze && lowestRemaining(e) !== 0;
  const all = [
    ...accounts.map(({ instance, account }) => ({ kind: "cpa" as const, instance, account, available: canUse(account), attention: needsAttention(account), lowest: account.quota_exhausted ? 0 : lowestRemaining(account),
      text: [instance.id, instance.label, account.name, account.label, account.email, account.provider, account.project_id, account.note, account.plan, account.tier_id, ...(instance.linked_providers ?? [])] })),
    ...subscriptions.map(e => ({ kind: "direct" as const, entry: e, available: directOK(e), attention: !directOK(e) || (lowestRemaining(e) ?? 1) <= 0.2, lowest: lowestRemaining(e),
      text: [e.vendor, e.kind, e.id, e.provider_id, e.key_name, e.account, e.plan, e.tier_id] })),
    ...keys.map(k => ({ kind: "key" as const, entry: k, available: k.enabled && !k.freeze, attention: !k.enabled || !!k.freeze, lowest: null,
      text: [k.provider_id, k.key_name, ...k.models] })),
  ];
  const usableAccounts = all.filter(e => e.available);
  const attentionAccountCount = all.filter(e => e.attention).length;
  const alertCount = all.filter(e => e.lowest !== null && e.lowest <= 0.2).length;
  const drainedCount = all.filter(e => e.lowest === 0).length;
  const shown = all.filter(e => (instanceID ? e.kind === "cpa" && e.instance.id === instanceID && (!accountID || String(e.account.auth_index) === accountID) : source === "all" || source === e.kind)
    && (statusFilter === "all" || (statusFilter === "usable" ? e.available : e.attention))
    && e.text.filter(Boolean).join(" ").toLowerCase().includes(keyword.trim().toLowerCase()));
  const shownAccounts = shown.length;
  function clearFilter() {
    setKeyword(""); setStatusFilter("all"); setSource("all");
    clearTarget();
  }
  async function fetchResetCredits() {
    try {
      setResetData(await api.cpaResetCredits());
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        setResetHidden(true);
        return;
      }
      setResetError(errorText(error));
      toast.error(`读取重置卡失败：${errorText(error)}`);
    }
  }

  async function loadResetCredits() {
    if (resetLoading) return;
    setResetLoading(true);
    setResetError("");
    try {
      await fetchResetCredits();
    } finally {
      setResetLoading(false);
    }
  }

  async function useResetCredit(instance: CPAAccountInstance, account: CPAAccount) {
    const name = account.label || account.name || "该账号";
    const ok = await confirm({
      title: "使用一张重置卡",
      message: `将为 ${name} 使用一张重置卡。该操作会真实改变账号状态，默认使用最快过期的一张；确定继续吗？`,
      confirmLabel: "使用一张",
      danger: true,
    });
    if (!ok) return;
    setResetLoading(true);
    try {
      await api.useCpaResetCredit({
        instance: instance.id,
        authIndex: String(account.auth_index ?? ""),
      });
      toast.success("重置卡已使用。");
      await Promise.all([fetchResetCredits(), accountsQuery.refetch()]);
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        setResetHidden(true);
      } else {
        toast.error(`使用重置卡失败：${errorText(error)}`);
      }
    } finally {
      setResetLoading(false);
    }
  }

  async function refreshAccounts() {
    const restoreSearchFocus = Boolean(keyword.trim());
    await accountsQuery.refetch();
    // 刷新期间页面会重绘；搜索框有内容时把焦点还回去，避免用户继续输入时发现光标跑了。
    if (restoreSearchFocus) requestAnimationFrame(() => searchRef.current?.focus());
  }

  async function changeAccountStatus(instance: CPAAccountInstance, account: CPAAccount) {
    const authIndex = String(account.auth_index ?? "");
    if (!authIndex || !account.name || accountAction) return;
    const disabled = !account.disabled;
    if (disabled) {
      const accepted = await confirm({
        title: "停用 CPA 账号",
        message: "将停用 " + (account.label || account.name) + "。该账号会立即退出 CPA 自己的候选池；这不是 AMKR 的额度冻结，也不会修改 AMKR 的供应商 Key 配置。",
        confirmLabel: "停用账号",
        danger: true,
      });
      if (!accepted) return;
    }
    const actionId = instance.id + ":" + authIndex + ":status";
    setAccountAction(actionId);
    try {
      await api.setCPAAccountStatus(instance.id, authIndex, account.name, disabled);
      toast.success(disabled ? "CPA 账号已停用。" : "CPA 账号已启用。");
      await accountsQuery.refetch();
    } catch (error) {
      toast.error("修改 CPA 账号状态失败：" + errorText(error));
    } finally {
      setAccountAction("");
    }
  }

  async function resetAccountRouting(instance: CPAAccountInstance, account: CPAAccount) {
    const authIndex = String(account.auth_index ?? "");
    if (!authIndex || accountAction) return;
    const accepted = await confirm({
      title: "清除 CPA 冷却与路由状态",
      message: "将仅清除 " + (account.label || account.name || authIndex) + " 在 CPA 中的 quota/cooldown 路由状态。这不会解除 AMKR 额度冻结、不修改 AMKR 供应商 Key，也不会恢复上游真实额度；若上游仍限流，CPA 可能再次进入冷却。",
      confirmLabel: "清除冷却状态",
      danger: true,
    });
    if (!accepted) return;
    const actionId = instance.id + ":" + authIndex + ":reset";
    setAccountAction(actionId);
    try {
      await api.resetCPAAccountRouting(instance.id, authIndex);
      toast.success("CPA 冷却与路由状态已清除。");
      await accountsQuery.refetch();
    } catch (error) {
      toast.error("清除 CPA 冷却状态失败：" + errorText(error));
    } finally {
      setAccountAction("");
    }
  }

  const pageHead = (
    <PageHeader
      title="账号资源"
      description="按账号查看 CPA、直接订阅与供应商 Key，每 60 秒自动刷新。"
      actions={(
        <>
          {accountsQuery.isFetching && report ? <span className="text-meta text-ink-3">正在刷新…</span> : null}
          <Button size="sm" variant="secondary" loading={accountsQuery.isFetching} onClick={() => void refreshAccounts()}>
            刷新
          </Button>
          <Button size="sm" variant="secondary" onClick={() => setConfigOpen(true)}>默认冻结规则</Button>
          <Button size="sm" onClick={() => navigate("subscriptions")}>订阅管理</Button>
        </>
      )}
    />
  );

  if (accountsQuery.isPending && !report) {
    return (
      <div className="flex min-w-0 flex-col gap-3">
        {pageHead}
        <Skeleton variant="table" className="h-32" />
      </div>
    );
  }

  return (
    <div className="flex min-w-0 flex-col gap-3">
      {pageHead}

      {accountsQuery.error ? (
        <Banner tone="critical" title="读取账号资源失败">{errorText(accountsQuery.error)}</Banner>
      ) : null}
      {resetError ? <Banner tone="critical" title="读取重置卡失败">{resetError}</Banner> : null}

      <MetricStrip>
        <MetricCell
          className="stat"
          label="可用账号"
          value={`${usableAccounts.length} / ${all.length}`}
          hint={`${instances.length} 个实例 · ${subscriptions.length} 条订阅 · ${keys.length} 把普通 Key${readableInstances.length < instances.length ? ` · ${instances.length - readableInstances.length} 个实例读取失败` : ""}`}
          tone={readableInstances.length < instances.length ? "critical" : "neutral"}
        />
        <MetricCell
          className="stat"
          label="额度告警"
          value={formatCount(alertCount)}
          hint={alertCount ? `其中 ${drainedCount} 个已用尽` : "没有剩余不超过 20% 的已知窗口"}
          tone={drainedCount ? "critical" : alertCount ? "warn" : "neutral"}
        />
        <MetricCell
          className="stat"
          label="冻结 Key"
          value={formatCount(freezes.length)}
          hint={freezes.length
            ? "对应 Key 已退出 AMKR 选路"
            : guard?.enabled === false ? "后台自动检测已关闭" : "当前没有 Key 被冻结"}
          tone={freezes.length ? "critical" : "neutral"}
        />
      </MetricStrip>

      <div className="flex flex-wrap items-center gap-2 rounded-panel border border-rule bg-panel px-3.5 py-2.5 shadow-[var(--shadow-deck)]">
        <Input
          ref={searchRef}
          type="search"
          size="sm"
          className="w-[240px]"
          placeholder="搜索账号、邮箱、供应商、Key 或模型…"
          aria-label="搜索账号、邮箱、供应商或项目"
          value={keyword}
          onChange={(event) => setKeyword(event.target.value)}
        />
        <select aria-label="资源来源" className="rounded-control border border-rule bg-panel px-2 py-1 text-meta text-ink" value={instanceID ? "cpa" : source}
          onChange={e => { setSource(e.target.value); clearTarget(); }}>
          <option value="all">全部来源</option><option value="cpa">CPA 账号</option><option value="direct">直接订阅</option><option value="key">供应商 Key</option>
        </select>
        <Segmented
          aria-label="筛选账号状态"
          value={statusFilter}
          onValueChange={(value) => setStatusFilter(value as StatusFilter)}
          options={STATUS_FILTERS.map((option) => ({
            ...option,
            label: option.value === "all"
              ? `${option.label} (${all.length})`
              : option.value === "usable" ? `${option.label} (${usableAccounts.length})` : `${option.label} (${attentionAccountCount})`,
          }))}
        />
        <span className="ml-auto font-mono text-[11px] text-ink-3">显示 {shownAccounts} / {all.length} 个账号</span>
      </div>
      {instanceID && <Button size="sm" onClick={clearFilter}>实例：{instanceID}{accountID && ` · 账号 ${accountID}`} · 清除筛选</Button>}
      {instances.filter(i => i.ok === false && (instanceID ? instanceID === i.id : source === "all" || source === "cpa")).map(i => <Banner key={i.id} tone="warn" title={i.label || i.id}
        action={<Button size="sm" onClick={() => navigate("subscriptions", { instance: i.id })}>查看实例</Button>}>{i.error || "暂时无法读取该实例的账号"}</Banner>)}
      {!shownAccounts && <Panel><Empty title={all.length ? "没有找到匹配的账号。" : "还没有账号资源"}
        description={all.length ? "请调整搜索词、来源或状态。" : "在订阅管理接入 CPA，或在供应商中添加直接订阅和普通 API Key。"}
        action={all.length ? <Button onClick={clearFilter}>重置筛选</Button> : <Button onClick={() => navigate("providers")}>前往供应商</Button>} /></Panel>}
      <div className="account-cards-grid grid items-start gap-3 md:grid-cols-2 xl:grid-cols-3">
        {shown.map((resource, index) => {
          if (resource.kind === "direct") {
            const { entry } = resource;
            const target = entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : "";
            return <SubscriptionCard key={`direct:${entry.id || target}`} entry={entry} now={now}
              releasingFreeze={releaseFreeze} releasingKey={releasing}
              onConfigurePolicy={target ? () => openPolicy("subscription", target, `${entry.vendor || entry.id || target} · 冻结规则`) : null}
              policy={findAccountPolicy(policies, "subscription", target)} policyAvailable={policyAvailable} />;
          }
          if (resource.kind === "key") {
            const { entry } = resource;
            return <ProviderKeyCard key={`key:${freezeLookupKey(entry.provider_id, entry.key_name)}`} entry={entry}
              revision={report?.config_revision} releasing={releasing} release={releaseFreeze} />;
          }
          const { instance, account } = resource;
          const authIndex = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
          const title = account.label || account.name || "未命名账号";
          const total = (Number(account.success) || 0) + (Number(account.failed) || 0);
          const status = statusBadge(account);
          const resetInfo = resetInfoFor(resetData, instance, account);
          const supported = ["codex", "claude"].includes(String(account.provider || "").toLowerCase());
          return (
            <article key={`${instance.id}-${authIndex || index}`} className="account-card flex min-w-0 flex-col gap-3 rounded-panel border border-rule bg-panel p-3">
              <div className="flex items-start justify-between gap-2">
                <div className="min-w-0">
                  <button className="mb-1 max-w-full truncate text-meta text-accent hover:underline" title="前往订阅管理" onClick={() => navigate("subscriptions", { instance: instance.id })}>{instance.label || instance.id}</button>
                  <h3 className="truncate text-body font-semibold text-ink">{title}</h3>
                  <div className="mt-1 flex flex-wrap items-center gap-1.5">
                    <Badge tone="neutral">{account.provider || "未知"}</Badge>
                    <span title={account.status_message || undefined}><Badge tone={status.tone}>{status.text}</Badge></span>
                    {account.quota_exhausted ? <Badge tone="critical">额度用尽</Badge> : null}
                    {account.quota_below_floor ? <Badge tone="warn">低于底限</Badge> : null}
                  </div>
                </div>
                <DropdownMenu
                  align="end"
                  trigger={(
                    <IconButton
                      aria-label={`${title} 的账号操作`}
                      size="sm"
                      loading={accountAction.startsWith(`${instance.id}:${authIndex}:`)}
                    >
                      <MoreHorizontal aria-hidden className="size-4" />
                    </IconButton>
                  )}
                >
                  <DropdownMenuItem onSelect={() => setAccountConfigTarget({ instance, account })}>账号配置</DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    danger={!account.disabled}
                    disabled={Boolean(accountAction) || !authIndex || !account.name}
                    onSelect={() => void changeAccountStatus(instance, account)}
                  >
                    {account.disabled ? "启用账号" : "停用账号"}
                  </DropdownMenuItem>
                  <DropdownMenuItem disabled={Boolean(accountAction) || !authIndex} onSelect={() => void resetAccountRouting(instance, account)}>
                    清除冷却
                  </DropdownMenuItem>
                </DropdownMenu>
              </div>

              {/* 邮箱/名称/档位一行；授权与项目另起一行——project_id 可能是长串，
                  和文件标识挤在同一行会把卡片撑破。长串在自己的徽标里截断，完整值在 title 里。 */}
              <div className="flex flex-wrap items-center gap-1.5">
                {account.email && account.email !== title ? <span className="text-meta text-ink-3">{account.email}</span> : null}
                {account.name && account.name !== title ? <span className="text-meta text-ink-3">{account.name}</span> : null}
                {account.note ? <span className="w-full text-meta text-ink-3">{String(account.note)}</span> : null}
                {account.plan ? <Badge tone="neutral">{account.plan}</Badge> : null}
                {account.tier_id ? <Badge tone="neutral">{account.tier_id}</Badge> : null}
              </div>

              <QuotaSection account={account} now={now} />
              <AccountUsage account={account} />

              <details className="text-meta text-ink-3">
                <summary className="w-fit cursor-pointer">诊断信息</summary>
                <div className="mt-2 space-y-1.5 rounded-control bg-sunken/50 p-2.5">
                  {authIndex ? <div>凭据标识：<span className="font-mono">{authIndex}</span></div> : null}
                  {account.account_type ? <div>授权类型：{account.account_type}</div> : null}
                  {account.project_id ? <div className="break-all">项目：{account.project_id}</div> : null}
                  <div>调用 {formatCount(total)} 次 · 成功率 {formatPercent(account.success, total)} · 成功 {formatCount(account.success)} / 失败 {formatCount(account.failed)}</div>
                  <RecentBars buckets={account.recent_requests} />
                  {account.signals && Object.keys(account.signals).length ? (
                    <div className="space-y-0.5 font-mono text-[11px]">
                      <div className="font-sans">原始信号（{Object.keys(account.signals).length} 项）</div>
                      {Object.entries(account.signals).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => (
                        <div key={name}>{name}: {String(value)}</div>
                      ))}
                    </div>
                  ) : null}
                </div>
              </details>

              {supported && !resetHidden ? (
                <div className="rounded-control border border-rule bg-sunken/40 p-2.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="min-w-0">
                      <div className="text-[11px] text-ink-3">重置卡</div>
                      {resetInfo ? (
                        <div className="mt-0.5 text-meta text-ink-2">
                          可用 {formatCount(resetInfo.available_count ?? 0)} 次重置（{formatCount(resetInfo.credits?.length ?? 0)} 张卡） · {nearestExpiry(resetInfo)}
                          {resetInfo.redeemable_count === 0 ? <span className="text-ink-3">（当前不可兑换）</span> : null}
                          {resetInfo.cooldown_until ? <span className="text-ink-3"> · 冷却至 {formatDateTime(resetInfo.cooldown_until)}</span> : null}
                          {resetInfo.reason ? <span className="text-ink-3"> · {resetInfo.reason}</span> : null}
                        </div>
                      ) : (
                        <div className="mt-0.5 text-meta text-ink-3">按需读取，避免频繁访问上游</div>
                      )}
                      {resetInfo?.error ? <div className="mt-0.5 text-[11px] text-critical-ink">{resetInfo.error}</div> : null}
                    </div>
                    {resetInfo ? (
                      <Button
                        size="sm"
                        variant="danger-ghost"
                        disabled={resetLoading || resetInfo.eligible === false || (resetInfo.redeemable_count ?? resetInfo.available_count ?? 0) <= 0}
                        loading={resetLoading}
                        onClick={() => void useResetCredit(instance, account)}
                      >
                        使用一张
                      </Button>
                    ) : (
                      <Button size="sm" variant="secondary" loading={resetLoading} onClick={() => void loadResetCredits()}>
                        查看重置卡
                      </Button>
                    )}
                  </div>
                </div>
              ) : null}
            </article>
          );
        })}
      </div>
      {accountConfigTarget ? (
        <CPAAccountConfigSheet
          key={accountConfigTarget.instance.id + ":" + String(accountConfigTarget.account.auth_index ?? "")}
          instance={accountConfigTarget.instance}
          account={accountConfigTarget.account}
          open
          onOpenChange={(open) => {
            if (!open) setAccountConfigTarget(null);
          }}
        />
      ) : null}

      {configOpen ? (
        <QuotaFreezeConfigSheet
          open={configOpen}
          onOpenChange={setConfigOpen}
          onSaved={() => setConfigOpen(false)}
        />
      ) : null}

      {policyTarget ? (
        <QuotaFreezePolicySheet
          key={`${policyTarget.scope}:${policyTarget.target}`}
          open
          onOpenChange={(open) => {
            if (!open) setPolicyTarget(null);
          }}
          scope={policyTarget.scope}
          target={policyTarget.target}
          title={policyTarget.title}
          onSaved={() => setPolicyTarget(null)}
        />
      ) : null}
    </div>
  );
}
