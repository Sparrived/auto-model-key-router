// L3 账号详情抽屉：在「账号资源」与「订阅管理」两页共用，编辑与诊断不离开当前列表上下文。
// CPA 账号分 3 页签（额度与预测 / 用量统计 / 运维与诊断）；直接订阅分 2 页签；普通 Key 单视图。

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { ExternalLink, RefreshCw, RotateCcw, Sparkles } from "lucide-react";
import { toast } from "sonner";
import { navigate } from "@/app/router";
import { api } from "@/lib/api";
import { ProviderIcon } from "@/lib/brand-icons";
import { errorText, formatCount, formatDateTime, formatPercent } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import { freezeLookupKey, freezeReasonText, freezeResetCountdown, freezeTriggerText } from "@/lib/quota-freeze";
import type {
  CPAAccount,
  CPAAccountInstance,
  CPAResetCreditsInfo,
  CPASubscription,
  ProviderAccountResource,
  QuotaFreeze,
  QuotaFreezePolicy,
  SettingsData,
} from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { CopyChip } from "@/components/ui/CopyChip";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Sheet } from "@/components/ui/Sheet";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/Tabs";
import { Textarea } from "@/components/ui/Textarea";
import { QuotaWindowDetailCard } from "./quota-forecast-detail";
import { useUsagePrices } from "./quota-forecast";
import { UsagePanel } from "./usage-panel";
import {
  displayWindows,
  effectiveThresholds,
  formatMetricValue,
  PolicyBadge,
  quotaHint,
  statusBadge,
  thresholdForWindow,
} from "./shared";

export type DetailTarget =
  | { kind: "cpa"; instance: CPAAccountInstance; account: CPAAccount }
  | { kind: "direct"; entry: CPASubscription }
  | { kind: "key"; entry: ProviderAccountResource };

export interface AccountDetailSheetProps {
  target: DetailTarget | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  now: number;
  settings?: SettingsData;
  policies?: QuotaFreezePolicy[];
  policyAvailable: boolean;
  /** 来源页面：决定头部上下文跳转链接是指向「订阅管理」还是「账号资源」。 */
  from?: "accounts" | "subscriptions";
  configRevision?: string;
  releasingKey: string | null;
  onReleaseFreeze: (freeze: Pick<QuotaFreeze, "provider_id" | "key_name">) => void;
  onConfigurePolicy?: (scope: QuotaFreezePolicy["scope"], target: string, title: string) => void;
  // CPA 账号运维动作
  accountAction?: string;
  onChangeAccountStatus?: (instance: CPAAccountInstance, account: CPAAccount) => void;
  onResetAccountRouting?: (instance: CPAAccountInstance, account: CPAAccount) => void;
  // 重置卡按需状态
  resetInfo?: CPAResetCreditsInfo | null;
  resetHidden?: boolean;
  resetLoading?: boolean;
  onLoadResetCredits?: () => void;
  onUseResetCredit?: (instance: CPAAccountInstance, account: CPAAccount) => void;
  // 普通供应商 Key 启停
  onToggleProviderKey?: (entry: ProviderAccountResource) => void;
  togglingProviderKey?: boolean;
}

function nearestExpiry(info: CPAResetCreditsInfo): string {
  const values = (info.credits ?? [])
    .map((credit) => (credit.expires_at ? Date.parse(credit.expires_at) : NaN))
    .filter((value) => Number.isFinite(value));
  if (!values.length) return "无到期时间";
  return `最近 ${formatDateTime(new Date(Math.min(...values)).toISOString())} 过期`;
}

function RecentBarsChart({ buckets }: { buckets: CPAAccount["recent_requests"] }) {
  const list = buckets ?? [];
  if (!list.length) return null;
  const peak = Math.max(...list.map((b) => (Number(b.success) || 0) + (Number(b.failed) || 0)), 1);
  return (
    <div className="space-y-1.5 rounded-control border border-rule bg-sunken/35 p-3">
      <div className="flex items-center justify-between text-meta">
        <span className="font-medium text-ink-2">最近调用分布</span>
        <span className="text-[11px] text-ink-3">{list.length} 个 10 分钟等距桶</span>
      </div>
      <div className="flex h-8 items-end gap-1" aria-label="最近调用分布">
        {list.map((bucket, index) => {
          const success = Number(bucket.success) || 0;
          const failed = Number(bucket.failed) || 0;
          const height = Math.max(3, Math.round(((success + failed) / peak) * 28));
          const tone = failed ? "bg-critical" : success ? "bg-accent" : "bg-rule-strong";
          return (
            <div
              key={`${bucket.time ?? index}-${index}`}
              className={`min-w-1.5 flex-1 rounded-[2px] ${tone}`}
              style={{ height }}
              title={`${bucket.time ?? `第 ${index + 1} 个桶`}：成功 ${success} / 失败 ${failed}`}
            />
          );
        })}
      </div>
    </div>
  );
}

function InlineAccountFieldsForm({ instance, account }: { instance: CPAAccountInstance; account: CPAAccount }) {
  const client = useQueryClient();
  const initialLabel = account.label ?? "";
  const initialNote = String(account.note ?? "");
  const [label, setLabel] = useState(initialLabel);
  const [note, setNote] = useState(initialNote);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const authIndex = String(account.auth_index ?? "");
  const identifiable = Boolean(authIndex && account.name);
  const dirty = label !== initialLabel || note !== initialNote;

  async function save() {
    if (saving || !identifiable || !dirty) return;
    const fields: { label?: string; note?: string } = {};
    if (label !== initialLabel) fields.label = label.trim();
    if (note !== initialNote) fields.note = note.trim();
    setSaving(true);
    setError("");
    try {
      await api.updateCPAAccountFields(instance.id, authIndex, account.name || "", fields);
      toast.success("CPA 账号信息已保存。");
      await client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
    } catch (cause) {
      setError(errorText(cause));
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="space-y-3 rounded-panel border border-rule bg-panel p-3.5">
      <div className="flex items-center justify-between gap-2">
        <span className="text-dense font-semibold text-ink">账号名称与备注</span>
        {dirty ? (
          <Button size="sm" variant="primary" loading={saving} disabled={!identifiable} onClick={() => void save()}>
            保存到 CPA
          </Button>
        ) : null}
      </div>
      {!identifiable ? (
        <Banner tone="critical">账号缺少 name 或 auth_index，无法安全定位到 CPA 凭据。</Banner>
      ) : null}
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label="显示名称" hint="写入 CPA 凭据的 label；留空清除自定义名称。">
          <Input value={label} disabled={saving || !identifiable} onChange={(e) => setLabel(e.target.value)} />
        </Field>
        <Field label="备注" hint="写入 CPA 凭据的 note，用于记录归属与用途。">
          <Textarea className="min-h-16" value={note} disabled={saving || !identifiable} onChange={(e) => setNote(e.target.value)} />
        </Field>
      </div>
      {error ? <Banner tone="critical" title="保存失败">{error}</Banner> : null}
    </div>
  );
}

function SignalsTable({ signals }: { signals?: Record<string, unknown> }) {
  const entries = Object.entries(signals ?? {}).sort(([a], [b]) => a.localeCompare(b));
  if (!entries.length) return null;
  return (
    <details className="rounded-panel border border-rule bg-sunken/35 px-3.5 py-2.5 text-meta">
      <summary className="cursor-pointer font-medium text-ink-2">原始信号（{entries.length} 项）</summary>
      <dl className="mt-2.5 grid grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)] gap-x-3 gap-y-1 border-t border-rule pt-2 font-mono text-[11px]">
        {entries.map(([key, value]) => (
          <div key={key} className="contents">
            <dt className="truncate text-ink-3" title={key}>{key}</dt>
            <dd className="break-all text-ink-2">{String(value)}</dd>
          </div>
        ))}
      </dl>
    </details>
  );
}

export function AccountDetailSheet({
  target,
  open,
  onOpenChange,
  now,
  settings,
  policies,
  policyAvailable,
  from = "accounts",
  configRevision,
  releasingKey,
  onReleaseFreeze,
  onConfigurePolicy,
  accountAction = "",
  onChangeAccountStatus,
  onResetAccountRouting,
  resetInfo,
  resetHidden = false,
  resetLoading = false,
  onLoadResetCredits,
  onUseResetCredit,
  onToggleProviderKey,
  togglingProviderKey = false,
}: AccountDetailSheetProps) {
  const prices = useUsagePrices(open && Boolean(target && target.kind !== "key"));

  if (!target) return null;

  if (target.kind === "cpa") {
    const { instance, account } = target;
    const authIndex = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
    const title = account.label || account.name || account.email || "未命名账号";
    const status = statusBadge(account);
    const offset = Number(account.server_time_offset_ms) || 0;
    const windows = displayWindows(account);
    const thresholds = effectiveThresholds(settings, policies, "cpa_instance", instance.id);
    const totalCalls = (Number(account.success) || 0) + (Number(account.failed) || 0);
    const supportedReset = ["codex", "claude"].includes(String(account.provider || "").toLowerCase());
    const busyAccount = accountAction.startsWith(`${instance.id}:${authIndex}:`);

    // 分资源/模型组
    const groups = new Map<string, typeof windows>();
    for (const win of windows) {
      const resLabel = win.resource === "image" || win.image_quota ? "生图额度" : win.resource === "text" ? "文本额度" : "";
      const name = [resLabel, win.group?.trim()].filter(Boolean).join(" · ");
      if (!groups.has(name)) groups.set(name, []);
      groups.get(name)!.push(win);
    }

    const byModel = Object.entries(account.model_quotas ?? {}).flatMap(([model, value]) => {
      const unique = (value.windows ?? []).filter((w) => !account.display_windows?.some((d) =>
        !!w.key && d.key === w.key && d.window_minutes === w.window_minutes && (d.group ?? "") === (w.group ?? "")
        && (w.resource ? d.resource === w.resource : d.observed_at === w.observed_at && d.reset_at === w.reset_at && d.remaining === w.remaining),
      ));
      return unique.length ? [{ model, windows: unique }] : [];
    });

    return (
      <Sheet
        open={open}
        onOpenChange={onOpenChange}
        width="lg"
        title={
          <span className="inline-flex items-center gap-2">
            <ProviderIcon id={account.provider} baseUrl={instance.base_url} size={18} className="shrink-0 text-ink-2" />
            <span className="truncate">{title}</span>
          </span>
        }
        subtitle={
          <span className="inline-flex flex-wrap items-center gap-1.5">
            <span>{instance.label || instance.id}</span>
            <span>·</span>
            <span>{account.provider || "未知"}</span>
            {account.plan ? <><span>·</span><span>{account.plan}</span></> : null}
            {account.tier_id ? <><span>·</span><span>{account.tier_id}</span></> : null}
          </span>
        }
        footer={
          <div className="flex w-full items-center justify-between gap-2">
            <Button
              size="sm"
              variant="ghost"
              trailingIcon={<ExternalLink aria-hidden className="size-3.5" />}
              onClick={() => {
                onOpenChange(false);
                if (from === "accounts") {
                  navigate("subscriptions", { instance: instance.id });
                } else {
                  navigate("accounts", { instance: instance.id, account: authIndex });
                }
              }}
            >
              {from === "accounts" ? "在订阅管理查看所属实例" : "在账号资源页定位"}
            </Button>
            <Button variant="secondary" onClick={() => onOpenChange(false)}>关闭</Button>
          </div>
        }
      >
        <div className="space-y-4">
          <div className="flex flex-wrap items-center gap-1.5">
            <Badge tone={status.tone} dot>{status.text}</Badge>
            {account.quota_exhausted ? <Badge tone="critical">额度用尽</Badge> : null}
            {account.quota_below_floor ? <Badge tone="warn">低于底限</Badge> : null}
            {account.email && account.email !== title ? <span className="ml-1 text-meta text-ink-3">{account.email}</span> : null}
          </div>

          <Tabs defaultValue="quota">
            <TabsList aria-label="账号详情分区" className="max-w-full overflow-x-auto">
              <TabsTrigger value="quota" className="shrink-0 whitespace-nowrap">额度与预测</TabsTrigger>
              <TabsTrigger value="usage" className="shrink-0 whitespace-nowrap">用量统计</TabsTrigger>
              <TabsTrigger value="ops" className="shrink-0 whitespace-nowrap">运维与诊断</TabsTrigger>
            </TabsList>

            <TabsContent value="quota" className="space-y-3">
              {!windows.length ? (
                <Banner tone="neutral">{quotaHint(account)}</Banner>
              ) : (
                Array.from(groups, ([groupName, entries]) => (
                  <div key={groupName || "default"} className="space-y-2">
                    {groupName ? (
                      <div className="text-meta font-semibold text-ink-2">{groupName}</div>
                    ) : null}
                    <div className="space-y-2.5">
                      {entries.map((win, index) => (
                        <QuotaWindowDetailCard
                          key={`${win.key ?? win.window ?? index}-${index}`}
                          window={win}
                          now={now}
                          offset={offset}
                          threshold={thresholdForWindow(win, thresholds)}
                          prices={prices.data}
                        />
                      ))}
                    </div>
                  </div>
                ))
              )}

              {account.quota_error && windows.length ? (
                <Banner tone="warn">{quotaHint(account)}</Banner>
              ) : null}

              {(account.summary ?? []).length ? (
                <div className="flex flex-wrap gap-1.5">
                  {(account.summary ?? []).map((metric, index) => (
                    <Badge key={`${metric.key ?? metric.label ?? index}`} tone="neutral">
                      {metric.label || metric.key} {formatMetricValue(metric)}
                    </Badge>
                  ))}
                </div>
              ) : null}

              {byModel.length ? (
                <details className="rounded-panel border border-rule bg-sunken/35 px-3.5 py-2.5 text-meta">
                  <summary className="cursor-pointer font-medium text-ink-2">逐模型额度（{byModel.length} 个模型）</summary>
                  <div className="mt-3 space-y-3 border-t border-rule pt-3">
                    {byModel.map(({ model, windows: modelWindows }) => (
                      <div key={model} className="space-y-2">
                        <div className="font-mono text-[12px] font-medium text-ink">{model}</div>
                        {modelWindows.map((win, index) => (
                          <QuotaWindowDetailCard
                            key={`${model}-${win.key ?? index}`}
                            window={win}
                            now={now}
                            offset={offset}
                            prices={prices.data}
                          />
                        ))}
                      </div>
                    ))}
                  </div>
                </details>
              ) : null}

              <p className="text-[11px] text-ink-3">
                预测与容量按近期观测均值粗估，仅用于排障与规划，不参与 AMKR 选路或冻结判定，也不代表套餐官方承诺。
              </p>
            </TabsContent>

            <TabsContent value="usage" className="space-y-3">
              <UsagePanel accounts={[account]} />
            </TabsContent>

            <TabsContent value="ops" className="space-y-4">
              <InlineAccountFieldsForm key={`${instance.id}:${authIndex}`} instance={instance} account={account} />

              {/* 快捷控制 */}
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-panel border border-rule bg-panel p-3.5">
                <div>
                  <div className="text-dense font-semibold text-ink">CPA 选路控制</div>
                  <div className="text-[11px] text-ink-3">直接作用于 CPA 凭据状态，与 AMKR 额度冻结相互独立。</div>
                </div>
                <div className="flex flex-wrap gap-2">
                  {onResetAccountRouting ? (
                    <Button
                      size="sm"
                      variant="secondary"
                      leadingIcon={<RotateCcw aria-hidden className="size-3.5" />}
                      disabled={Boolean(accountAction) || !authIndex}
                      loading={accountAction === `${instance.id}:${authIndex}:reset`}
                      onClick={() => onResetAccountRouting(instance, account)}
                    >
                      清除冷却
                    </Button>
                  ) : null}
                  {onChangeAccountStatus ? (
                    <Button
                      size="sm"
                      variant={account.disabled ? "secondary" : "danger-ghost"}
                      disabled={Boolean(accountAction) || !authIndex || !account.name}
                      loading={busyAccount && accountAction.endsWith(":status")}
                      onClick={() => onChangeAccountStatus(instance, account)}
                    >
                      {account.disabled ? "启用账号" : "停用账号"}
                    </Button>
                  ) : null}
                </div>
              </div>

              {/* 重置卡（仅 Claude / Codex 且未返回 404 时显示） */}
              {supportedReset && !resetHidden && onLoadResetCredits ? (
                <div className="space-y-2.5 rounded-panel border border-rule bg-panel p-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-1.5">
                      <Sparkles aria-hidden className="size-4 text-ink-3" />
                      <span className="text-dense font-semibold text-ink">额度重置卡</span>
                    </div>
                    <div className="flex items-center gap-2">
                      <Button
                        size="sm"
                        variant="secondary"
                        leadingIcon={<RefreshCw aria-hidden className="size-3.5" />}
                        loading={resetLoading}
                        onClick={onLoadResetCredits}
                      >
                        {resetInfo ? "重新查询" : "查询重置卡"}
                      </Button>
                      {resetInfo && onUseResetCredit ? (
                        <Button
                          size="sm"
                          variant="danger-ghost"
                          disabled={resetLoading || resetInfo.eligible === false || (resetInfo.redeemable_count ?? resetInfo.available_count ?? 0) <= 0}
                          loading={resetLoading}
                          onClick={() => onUseResetCredit(instance, account)}
                        >
                          使用一张
                        </Button>
                      ) : null}
                    </div>
                  </div>
                  {resetInfo ? (
                    <div className="grid grid-cols-3 gap-2 rounded-control bg-sunken/60 p-2.5 tabular-nums">
                      <div>
                        <div className="text-[11px] text-ink-3">可用重置</div>
                        <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{formatCount(resetInfo.available_count ?? 0)} 次</div>
                      </div>
                      <div>
                        <div className="text-[11px] text-ink-3">持有卡数</div>
                        <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{formatCount(resetInfo.credits?.length ?? 0)} 张</div>
                      </div>
                      <div>
                        <div className="text-[11px] text-ink-3">过期时间</div>
                        <div className="mt-0.5 text-[11px] text-ink-2">{nearestExpiry(resetInfo)}</div>
                      </div>
                    </div>
                  ) : (
                    <p className="text-meta text-ink-3">按需向上游查询重置卡余额，不随页面自动轮询。</p>
                  )}
                  {resetInfo?.redeemable_count === 0 ? (
                    <p className="text-[11px] text-warn-ink">当前不可兑换{resetInfo.reason ? `：${resetInfo.reason}` : ""}</p>
                  ) : resetInfo?.reason ? (
                    <p className="text-[11px] text-ink-3">{resetInfo.reason}</p>
                  ) : null}
                  {resetInfo?.cooldown_until ? (
                    <p className="text-[11px] text-ink-3">冷却至 {formatDateTime(resetInfo.cooldown_until)}</p>
                  ) : null}
                  {resetInfo?.error ? <Banner tone="critical">{resetInfo.error}</Banner> : null}
                </div>
              ) : null}

              {/* 诊断与元信息 */}
              <div className="space-y-3 rounded-panel border border-rule bg-panel p-3.5 tabular-nums">
                <div className="text-dense font-semibold text-ink">调用与凭据诊断</div>
                <div className="grid grid-cols-3 gap-2 rounded-control bg-sunken/60 p-2.5">
                  <div>
                    <div className="text-[11px] text-ink-3">累计调用</div>
                    <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{formatCount(totalCalls)} 次</div>
                  </div>
                  <div>
                    <div className="text-[11px] text-ink-3">成功率</div>
                    <div className="mt-0.5 font-mono text-dense font-semibold text-ink">{formatPercent(account.success, totalCalls)}</div>
                  </div>
                  <div>
                    <div className="text-[11px] text-ink-3">成功 / 失败</div>
                    <div className="mt-0.5 font-mono text-dense font-semibold text-ink">
                      {formatCount(account.success)} / {formatCount(account.failed)}
                    </div>
                  </div>
                </div>
                <RecentBarsChart buckets={account.recent_requests} />
                <dl className="grid gap-2 text-meta sm:grid-cols-2">
                  {authIndex ? (
                    <div>
                      <dt className="text-[11px] text-ink-3">凭据标识</dt>
                      <dd className="mt-0.5"><CopyChip text={authIndex} label="复制凭据标识" /></dd>
                    </div>
                  ) : null}
                  {account.name ? (
                    <div>
                      <dt className="text-[11px] text-ink-3">凭据文件</dt>
                      <dd className="mt-0.5"><CopyChip text={account.name} label="复制文件名" /></dd>
                    </div>
                  ) : null}
                  {account.account_type ? (
                    <div>
                      <dt className="text-[11px] text-ink-3">授权类型</dt>
                      <dd className="mt-0.5 text-ink">{account.account_type}</dd>
                    </div>
                  ) : null}
                  {account.project_id ? (
                    <div className="sm:col-span-2">
                      <dt className="text-[11px] text-ink-3">项目 ID</dt>
                      <dd className="mt-0.5"><CopyChip text={account.project_id} label="复制项目 ID" /></dd>
                    </div>
                  ) : null}
                </dl>
                <SignalsTable signals={account.signals} />
              </div>
            </TabsContent>
          </Tabs>
        </div>
      </Sheet>
    );
  }

  if (target.kind === "direct") {
    const { entry } = target;
    const subTarget = entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : "";
    const policy = subTarget ? policies?.find((p) => p.scope === "subscription" && p.target === subTarget) : undefined;
    const thresholds = effectiveThresholds(settings, policies, "subscription", subTarget);
    const freeze = entry.freeze;
    const freezeId = freeze ? freezeLookupKey(freeze.provider_id, freeze.key_name) : "";
    const windows = entry.windows ?? [];

    return (
      <Sheet
        open={open}
        onOpenChange={onOpenChange}
        width="lg"
        title={
          <span className="inline-flex items-center gap-2">
            <ProviderIcon id={entry.provider_id || entry.vendor} baseUrl={entry.base_url} size={18} className="shrink-0 text-ink-2" />
            <span className="truncate">{entry.vendor || entry.kind || entry.id || "直接订阅"}</span>
          </span>
        }
        subtitle={[entry.key_name ? `${entry.provider_id} · ${entry.key_name}` : entry.provider_id, entry.account, entry.plan || entry.tier_id].filter(Boolean).join(" · ")}
        footer={
          <div className="flex w-full items-center justify-between gap-2">
            <div className="flex items-center gap-2">
              {entry.provider_id ? (
                <Button size="sm" variant="secondary" trailingIcon={<ExternalLink aria-hidden className="size-3.5" />}
                  onClick={() => { onOpenChange(false); navigate("providers", { id: entry.provider_id }); }}>
                  管理供应商 Key
                </Button>
              ) : null}
              {subTarget && onConfigurePolicy ? (
                <Button size="sm" variant="secondary"
                  onClick={() => onConfigurePolicy("subscription", subTarget, `${entry.vendor || entry.id || subTarget} · 冻结规则`)}>
                  编辑冻结规则
                </Button>
              ) : null}
            </div>
            <Button variant="secondary" onClick={() => onOpenChange(false)}>关闭</Button>
          </div>
        }
      >
        <div className="space-y-4">
          <div className="flex flex-wrap items-center gap-1.5">
            <Badge tone="neutral">直接订阅 · 自动发现</Badge>
            <PolicyBadge policy={policy} available={policyAvailable} />
            {freeze ? <Badge tone={freeze.trigger === "threshold" ? "warn" : "critical"} dot>{freezeTriggerText(freeze)}</Badge> : null}
          </div>

          {freeze ? (
            <Banner
              tone={freeze.trigger === "threshold" ? "warn" : "critical"}
              title={freeze.trigger === "threshold" ? "此 Key 已被提前冻结" : "此 Key 已被自动冻结"}
              action={
                <Button size="sm" variant="secondary" loading={releasingKey === freezeId} onClick={() => onReleaseFreeze(freeze)}>
                  解除冻结
                </Button>
              }
            >
              <div>{freezeReasonText(freeze)}</div>
              {freezeResetCountdown(freeze, now) ? <div className="mt-0.5 font-mono text-[11px]">{freezeResetCountdown(freeze, now)}</div> : null}
            </Banner>
          ) : null}

          {entry.ok === false || entry.error ? (
            <Banner tone="critical">{entry.error || "读取订阅失败"}</Banner>
          ) : windows.length ? (
            <div className="space-y-2.5">
              {windows.map((win, index) => (
                <QuotaWindowDetailCard
                  key={`${win.key ?? index}`}
                  window={win}
                  now={now}
                  threshold={thresholdForWindow(win, thresholds)}
                  prices={prices.data}
                />
              ))}
            </div>
          ) : (
            <Banner tone="info">上游未返回可读的额度窗口{entry.status ? `（状态 ${entry.status}）` : ""}。</Banner>
          )}

          {(entry.summary ?? []).length ? (
            <div className="flex flex-wrap gap-1.5">
              {(entry.summary ?? []).map((metric, index) => (
                <Badge key={`${metric.key ?? index}`} tone="neutral">
                  {metric.label || metric.key} {formatMetricValue(metric)}
                </Badge>
              ))}
            </div>
          ) : null}

          <SignalsTable signals={entry.signals} />
        </div>
      </Sheet>
    );
  }

  // 普通供应商 Key
  const { entry } = target;
  const freeze = entry.freeze;
  const freezeId = freeze ? freezeLookupKey(freeze.provider_id, freeze.key_name) : "";
  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      width="md"
      title={
        <span className="inline-flex items-center gap-2">
          <ProviderIcon id={entry.provider_id} baseUrl={undefined} size={18} className="shrink-0 text-ink-2" />
          <span className="truncate font-mono">{entry.key_name}</span>
        </span>
      }
      subtitle={`普通供应商 Key · ${entry.provider_id}`}
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          <Button size="sm" variant="secondary" trailingIcon={<ExternalLink aria-hidden className="size-3.5" />}
            onClick={() => { onOpenChange(false); navigate("providers", { id: entry.provider_id }); }}>
            前往供应商页
          </Button>
          <Button variant="secondary" onClick={() => onOpenChange(false)}>关闭</Button>
        </div>
      }
    >
      <div className="space-y-4">
        <div className="flex flex-wrap items-center gap-2">
          <Badge tone={entry.enabled ? "good" : "neutral"} dot>{entry.enabled ? "已启用" : "已停用"}</Badge>
          {freeze ? <Badge tone={freeze.trigger === "threshold" ? "warn" : "critical"} dot>{freezeTriggerText(freeze)}</Badge> : null}
          {onToggleProviderKey ? (
            <Button
              size="sm"
              variant={entry.enabled ? "danger-ghost" : "secondary"}
              disabled={!configRevision}
              loading={togglingProviderKey}
              onClick={() => onToggleProviderKey(entry)}
              className="ml-auto"
            >
              {entry.enabled ? "停用此 Key" : "启用此 Key"}
            </Button>
          ) : null}
        </div>

        {freeze ? (
          <Banner
            tone={freeze.trigger === "threshold" ? "warn" : "critical"}
            title={freezeTriggerText(freeze)}
            action={
              <Button size="sm" variant="secondary" loading={releasingKey === freezeId} onClick={() => onReleaseFreeze(freeze)}>
                解除冻结
              </Button>
            }
          >
            <div>{freezeReasonText(freeze)}</div>
            {freezeResetCountdown(freeze, now) ? <div className="mt-0.5 font-mono text-[11px]">{freezeResetCountdown(freeze, now)}</div> : null}
          </Banner>
        ) : null}

        <div className="rounded-panel border border-rule bg-panel p-3.5">
          <div className="mb-2 text-meta font-semibold text-ink-2">关联模型（{entry.models.length}）</div>
          {entry.models.length ? (
            <div className="flex flex-wrap gap-1.5">
              {entry.models.map((model) => (
                <Badge key={model} tone="neutral">{model}</Badge>
              ))}
            </div>
          ) : (
            <p className="text-meta text-ink-3">尚未绑定模型，可前往供应商页探测并绑定。</p>
          )}
        </div>
      </div>
    </Sheet>
  );
}
