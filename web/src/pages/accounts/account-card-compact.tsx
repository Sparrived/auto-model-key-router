// 紧凑监控卡片视图（可选切换）：
// 严格只保留 L1 扫描信息（统一外壳 + 品牌图标 + 状态胶囊 + 精密 QuotaBar + 今日摘要），
// 彻底消灭旧版 800px 巨型卡片和 <details> 文本墙；普通供应商 Key 独立收在底部紧凑表避免高度割裂。

import { ChevronRight, MoreHorizontal, Sparkles } from "lucide-react";
import { navigate } from "@/app/router";
import { ProviderIcon } from "@/lib/brand-icons";
import { cn } from "@/lib/cn";
import { formatCount } from "@/lib/format";
import type { PriceIndex } from "@/lib/pricing";
import { freezeLookupKey, freezeTriggerText } from "@/lib/quota-freeze";
import type {
  CPAAccount,
  CPAAccountInstance,
  CPAResetCreditsInfo,
  ProviderAccountResource,
  QuotaFreeze,
  QuotaFreezePolicy,
  SettingsData,
} from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { SpeedBadge } from "./cpa-account-config";
import { Button, IconButton } from "@/components/ui/Button";
import { DropdownMenu, DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/DropdownMenu";
import { Panel } from "@/components/ui/Panel";
import { StatusDot } from "@/components/ui/StatusDot";
import { QuotaBarList } from "./quota-bar";
import { summarizeUsage } from "./usage-panel";
import {
  type AccountResourceItem,
  effectiveThresholds,
  formatMetricValue,
  quotaHint,
  statusBadge,
} from "./shared";

export interface AccountCardGridProps {
  items: AccountResourceItem[];
  now: number;
  settings?: SettingsData;
  policies?: QuotaFreezePolicy[];
  prices?: PriceIndex | null;
  configRevision?: string;
  releasingKey: string | null;
  accountAction: string;
  togglingKey: string | null;
  resetInfoOf: (instance: CPAAccountInstance, account: CPAAccount) => CPAResetCreditsInfo | null;
  onSelect: (item: AccountResourceItem) => void;
  onReleaseFreeze: (freeze: Pick<QuotaFreeze, "provider_id" | "key_name">) => void;
  onConfigurePolicy: (scope: QuotaFreezePolicy["scope"], target: string, title: string) => void;
  onEditAccountConfig: (instance: CPAAccountInstance, account: CPAAccount) => void;
  onChangeAccountStatus: (instance: CPAAccountInstance, account: CPAAccount) => void;
  onResetAccountRouting: (instance: CPAAccountInstance, account: CPAAccount) => void;
  onToggleProviderKey: (entry: ProviderAccountResource) => void;
}

export function AccountCardGrid({
  items,
  now,
  settings,
  policies,
  prices,
  configRevision,
  releasingKey,
  accountAction,
  togglingKey,
  resetInfoOf,
  onSelect,
  onReleaseFreeze,
  onConfigurePolicy,
  onEditAccountConfig,
  onChangeAccountStatus,
  onResetAccountRouting,
  onToggleProviderKey,
}: AccountCardGridProps) {
  const quotaItems = items.filter((item) => item.kind !== "key");
  const keyItems = items.filter((item): item is Extract<AccountResourceItem, { kind: "key" }> => item.kind === "key");

  return (
    <div className="space-y-4">
      {quotaItems.length ? (
        <div className="account-cards-grid grid items-stretch gap-3 md:grid-cols-2 xl:grid-cols-3">
          {quotaItems.map((item) => {
            const topAccent = item.frozen || item.lowest === 0
              ? "border-t-2 border-t-critical"
              : item.attention && !item.disabled
                ? "border-t-2 border-t-warn"
                : "";

            if (item.kind === "cpa") {
              const { instance, account } = item;
              const authIndex = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
              const status = statusBadge(account);
              const offset = Number(account.server_time_offset_ms) || 0;
              const thresholds = effectiveThresholds(settings, policies, "cpa_instance", instance.id);
              const resetInfo = resetInfoOf(instance, account);
              const today = account.usage_today ? summarizeUsage([account.usage_today], prices) : null;
              const busy = accountAction.startsWith(`${instance.id}:${authIndex}:`);

              return (
                <article
                  key={item.id}
                  className={cn(
                    "account-card flex min-w-0 flex-col gap-3 rounded-panel border border-rule bg-panel p-3.5 shadow-[var(--shadow-deck)] transition-colors hover:border-rule-strong",
                    topAccent,
                  )}
                >
                  <div className="flex items-start justify-between gap-2">
                    <div className="flex min-w-0 items-start gap-2.5">
                      <ProviderIcon id={account.provider} baseUrl={instance.base_url} size={18} className="mt-0.5 shrink-0 text-ink-2" />
                      <div className="min-w-0">
                        <h3 className="truncate text-body font-semibold text-ink" title={item.title}>{item.title}</h3>
                        <div className="mt-0.5 flex flex-wrap items-center gap-x-1.5 text-[11px] text-ink-3">
                          <button
                            type="button"
                            className="truncate text-accent hover:underline"
                            onClick={() => navigate("subscriptions", { instance: instance.id })}
                          >
                            {instance.label || instance.id}
                          </button>
                          {account.plan ? <span>· {account.plan}</span> : account.provider ? <span>· {account.provider}</span> : null}
                        </div>
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      <StatusDot tone={status.tone} size="sm" label={status.text} />
                      <DropdownMenu
                        align="end"
                        trigger={
                          <IconButton aria-label={`${item.title} 的账号操作`} size="sm" loading={busy}>
                            <MoreHorizontal aria-hidden className="size-4" />
                          </IconButton>
                        }
                      >
                        <DropdownMenuItem onSelect={() => onEditAccountConfig(instance, account)}>账号配置</DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => navigate("subscriptions", { instance: instance.id })}>查看所属实例</DropdownMenuItem>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          danger={!account.disabled}
                          disabled={Boolean(accountAction) || !authIndex || !account.name}
                          onSelect={() => onChangeAccountStatus(instance, account)}
                        >
                          {account.disabled ? "启用账号" : "停用账号"}
                        </DropdownMenuItem>
                        <DropdownMenuItem disabled={Boolean(accountAction) || !authIndex} onSelect={() => onResetAccountRouting(instance, account)}>
                          清除冷却
                        </DropdownMenuItem>
                      </DropdownMenu>
                    </div>
                  </div>

                  {((account.service_tier_policy && account.service_tier_policy !== "follow") || account.quota_exhausted || account.quota_below_floor || (resetInfo && (resetInfo.available_count ?? 0) > 0)) ? (
                    <div className="flex flex-wrap gap-1.5">
                      <SpeedBadge policy={account.service_tier_policy} />
                      {account.quota_exhausted ? <Badge tone="critical">额度用尽</Badge> : null}
                      {account.quota_below_floor ? <Badge tone="warn">低于底限</Badge> : null}
                      {resetInfo && (resetInfo.available_count ?? 0) > 0 ? (
                        <Badge tone="accent"><Sparkles aria-hidden className="size-2.5" />重置卡 ×{resetInfo.available_count}</Badge>
                      ) : null}
                    </div>
                  ) : null}

                  <div className="flex-1">
                    <QuotaBarList
                      account={account}
                      now={now}
                      offset={offset}
                      thresholds={thresholds}
                      prices={prices}
                      compact
                      narrow
                      maxRows={4}
                      emptyLabel={quotaHint(account)}
                    />
                  </div>

                  <div className="mt-auto flex items-center justify-between gap-2 border-t border-rule pt-2 text-[11px] tabular-nums text-ink-3">
                    <span className="truncate">
                      {today
                        ? `今日 ${formatCount(today.requests)} 次 · 等效 ${today.display}`
                        : (account.summary?.[0]
                            ? `${account.summary[0].label || account.summary[0].key} ${formatMetricValue(account.summary[0])}`
                            : account.email && account.email !== item.title ? account.email : "点击查看预测与诊断")}
                    </span>
                    <button
                      type="button"
                      onClick={() => onSelect(item)}
                      className="inline-flex shrink-0 items-center gap-0.5 font-medium text-ink-2 hover:text-ink"
                    >
                      详情
                      <ChevronRight aria-hidden className="size-3.5" />
                    </button>
                  </div>
                </article>
              );
            }

            // 直接订阅卡片（统一外壳）
            const { entry } = item;
            const subTarget = entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : "";
            const thresholds = effectiveThresholds(settings, policies, "subscription", subTarget);
            const freeze = entry.freeze;
            const freezeId = freeze ? freezeLookupKey(freeze.provider_id, freeze.key_name) : "";
            const tone = entry.ok === false || entry.error ? "critical" : freeze ? (freeze.trigger === "threshold" ? "warn" : "critical") : item.available ? "good" : "warn";
            const statusLabel = entry.ok === false || entry.error ? "读取失败" : freeze ? freezeTriggerText(freeze) : item.available ? "可用" : "耗尽";

            return (
              <article
                key={item.id}
                className={cn(
                  "account-card flex min-w-0 flex-col gap-3 rounded-panel border border-rule bg-panel p-3.5 shadow-[var(--shadow-deck)] transition-colors hover:border-rule-strong",
                  topAccent,
                )}
              >
                <div className="flex items-start justify-between gap-2">
                  <div className="flex min-w-0 items-start gap-2.5">
                    <ProviderIcon id={entry.provider_id || entry.vendor} baseUrl={entry.base_url} size={18} className="mt-0.5 shrink-0 text-ink-2" />
                    <div className="min-w-0">
                      <h3 className="truncate text-body font-semibold text-ink" title={item.title}>{item.title}</h3>
                      <div className="mt-0.5 flex flex-wrap items-center gap-x-1.5 text-[11px] text-ink-3">
                        <span className="font-mono text-ink-2">
                          {entry.key_name ? `${entry.provider_id} · ${entry.key_name}` : entry.provider_id}
                        </span>
                        <span>· 直接订阅</span>
                      </div>
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-1">
                    <StatusDot tone={tone} size="sm" label={statusLabel} />
                    <DropdownMenu
                      align="end"
                      trigger={
                        <IconButton aria-label={`${item.title} 的操作`} size="sm">
                          <MoreHorizontal aria-hidden className="size-4" />
                        </IconButton>
                      }
                    >
                      <DropdownMenuItem onSelect={() => onSelect(item)}>查看详情</DropdownMenuItem>
                      {subTarget ? (
                        <DropdownMenuItem onSelect={() => onConfigurePolicy("subscription", subTarget, `${entry.vendor || entry.id || subTarget} · 冻结规则`)}>
                          冻结规则
                        </DropdownMenuItem>
                      ) : null}
                      {entry.provider_id ? (
                        <DropdownMenuItem onSelect={() => navigate("providers", { id: entry.provider_id })}>管理供应商 Key</DropdownMenuItem>
                      ) : null}
                    </DropdownMenu>
                  </div>
                </div>

                <div className="flex-1">
                  {entry.ok === false || entry.error ? (
                    <p className="text-meta text-critical-ink">{entry.error || "读取失败"}</p>
                  ) : (
                    <QuotaBarList
                      account={entry}
                      now={now}
                      thresholds={thresholds}
                      prices={prices}
                      compact
                      narrow
                      maxRows={4}
                      emptyLabel="上游未返回可读窗口"
                    />
                  )}
                </div>

                <div className="mt-auto flex items-center justify-between gap-2 border-t border-rule pt-2 text-[11px] text-ink-3">
                  <div className="flex min-w-0 items-center gap-1.5">
                    {freeze ? (
                      <Button size="sm" variant="secondary" loading={releasingKey === freezeId} onClick={() => onReleaseFreeze(freeze)}>
                        解除冻结
                      </Button>
                    ) : entry.plan ? (
                      <Badge tone="neutral">{entry.plan}</Badge>
                    ) : (
                      <span>自动发现</span>
                    )}
                  </div>
                  <button
                    type="button"
                    onClick={() => onSelect(item)}
                    className="inline-flex shrink-0 items-center gap-0.5 font-medium text-ink-2 hover:text-ink"
                  >
                    详情
                    <ChevronRight aria-hidden className="size-3.5" />
                  </button>
                </div>
              </article>
            );
          })}
        </div>
      ) : null}

      {keyItems.length ? (
        <Panel title={`普通供应商 Key（${keyItems.length}）`} description="无独立额度窗口的常规 API Key，点击行可查看全部关联模型。" padding={false}>
          <div className="divide-y divide-rule">
            {keyItems.map((item) => {
              const { entry } = item;
              const keyId = freezeLookupKey(entry.provider_id, entry.key_name);
              const freeze = entry.freeze;
              return (
                <div key={item.id} className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2 px-3.5 py-2.5 text-meta hover:bg-hover">
                  <div className="flex min-w-[160px] flex-1 items-center gap-2.5">
                    <ProviderIcon id={entry.provider_id} baseUrl={undefined} size={16} className="shrink-0 text-ink-2" />
                    <button type="button" onClick={() => onSelect(item)} className="min-w-0 truncate text-left">
                      <span className="whitespace-nowrap font-mono font-semibold text-ink">{entry.key_name}</span>
                      <span className="ml-2 whitespace-nowrap text-ink-3">{entry.provider_id}</span>
                    </button>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <StatusDot tone={entry.enabled ? "good" : "neutral"} size="sm" label={entry.enabled ? "已启用" : "已停用"} />
                    {freeze ? <Badge tone={freeze.trigger === "threshold" ? "warn" : "critical"}>{freezeTriggerText(freeze)}</Badge> : null}
                    <span className="whitespace-nowrap font-mono text-[11px] text-ink-3">{formatCount(entry.models.length)} 模型</span>
                  </div>
                  <div className="flex items-center gap-1.5">
                    {freeze ? (
                      <Button size="sm" variant="secondary" loading={releasingKey === keyId} onClick={() => onReleaseFreeze(freeze)}>
                        解除冻结
                      </Button>
                    ) : null}
                    <Button
                      size="sm"
                      variant="secondary"
                      disabled={!configRevision}
                      loading={togglingKey === keyId}
                      onClick={() => onToggleProviderKey(entry)}
                    >
                      {entry.enabled ? "停用" : "启用"}
                    </Button>
                    <Button size="sm" variant="ghost" onClick={() => navigate("providers", { id: entry.provider_id })}>
                      管理 Key
                    </Button>
                  </div>
                </div>
              );
            })}
          </div>
        </Panel>
      ) : null}
    </div>
  );
}
