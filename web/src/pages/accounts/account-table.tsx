// 账号资源高密度监控表：把 CPA 账号、直接订阅与普通供应商 Key 统一在同一精密表格里，
// 通过 2px 左侧状态竖条 + QuotaBar 轨道条实现 1 秒扫视异常；点击行呼出 L3 详情抽屉。

import { MoreHorizontal, Sparkles } from "lucide-react";
import { navigate } from "@/app/router";
import { ProviderIcon } from "@/lib/brand-icons";
import { cn } from "@/lib/cn";
import { formatCount, formatPercent } from "@/lib/format";
import type { PriceIndex } from "@/lib/pricing";
import { freezeLookupKey, freezeTriggerText } from "@/lib/quota-freeze";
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
import { SpeedBadge } from "./cpa-account-config";
import { Button, IconButton } from "@/components/ui/Button";
import { DropdownMenu, DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/DropdownMenu";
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

export interface AccountTableProps {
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

function isInteractive(target: EventTarget | null): boolean {
  if (!(target instanceof Element)) return false;
  return Boolean(target.closest('button, a, input, select, textarea, [role="menuitem"], [data-row-action]'));
}

function rowStripeClass(item: AccountResourceItem): string {
  if (item.frozen || item.lowest === 0) return "shadow-[inset_3px_0_0_var(--critical)]";
  if (item.kind === "cpa" && (item.account.quota_exhausted || (!item.available && !item.disabled))) {
    return "shadow-[inset_3px_0_0_var(--critical)]";
  }
  if (item.attention && !item.disabled) return "shadow-[inset_3px_0_0_var(--warn)]";
  return "";
}

function TodayMetricCell({ item, prices }: { item: AccountResourceItem; prices?: PriceIndex | null }) {
  if (item.kind === "cpa") {
    const { account } = item;
    if (account.usage_today) {
      const sum = summarizeUsage([account.usage_today], prices);
      return (
        <div className="text-right tabular-nums">
          <div className="font-mono text-[12px] font-semibold text-ink">{sum.display}</div>
          <div className="text-[11px] text-ink-3">{formatCount(sum.requests)} 次</div>
        </div>
      );
    }
    const total = (Number(account.success) || 0) + (Number(account.failed) || 0);
    if (total > 0) {
      return (
        <div className="text-right tabular-nums">
          <div className="font-mono text-[12px] text-ink-2">{formatCount(total)} 次</div>
          <div className="text-[11px] text-ink-3">{formatPercent(account.success, total)}</div>
        </div>
      );
    }
    return <span className="block text-right font-mono text-meta text-ink-3">—</span>;
  }
  if (item.kind === "direct") {
    const first = item.entry.summary?.[0];
    if (first) {
      return (
        <div className="text-right tabular-nums">
          <div className="font-mono text-[12px] font-semibold text-ink">{formatMetricValue(first)}</div>
          <div className="truncate text-[11px] text-ink-3">{first.label || first.key}</div>
        </div>
      );
    }
    return <span className="block text-right font-mono text-meta text-ink-3">—</span>;
  }
  return (
    <div className="text-right tabular-nums">
      <div className="font-mono text-[12px] text-ink-2">{formatCount(item.entry.models.length)} 模型</div>
    </div>
  );
}

function DirectSubActions({
  entry,
  releasingKey,
  onSelect,
  onReleaseFreeze,
  onConfigurePolicy,
}: {
  entry: CPASubscription;
  releasingKey: string | null;
  onSelect: () => void;
  onReleaseFreeze: (freeze: Pick<QuotaFreeze, "provider_id" | "key_name">) => void;
  onConfigurePolicy: (scope: QuotaFreezePolicy["scope"], target: string, title: string) => void;
}) {
  const target = entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : "";
  const freeze = entry.freeze;
  const freezeId = freeze ? freezeLookupKey(freeze.provider_id, freeze.key_name) : "";
  return (
    <div className="flex items-center justify-end gap-1" data-row-action>
      {freeze ? (
        <Button size="sm" variant="secondary" loading={releasingKey === freezeId} onClick={() => onReleaseFreeze(freeze)}>
          解除冻结
        </Button>
      ) : null}
      <DropdownMenu
        align="end"
        trigger={
          <IconButton aria-label={`${entry.vendor || entry.id || "订阅"} 的操作`} size="sm">
            <MoreHorizontal aria-hidden className="size-4" />
          </IconButton>
        }
      >
        <DropdownMenuItem onSelect={onSelect}>查看详情</DropdownMenuItem>
        {target ? (
          <DropdownMenuItem onSelect={() => onConfigurePolicy("subscription", target, `${entry.vendor || entry.id || target} · 冻结规则`)}>
            冻结规则
          </DropdownMenuItem>
        ) : null}
        {entry.provider_id ? (
          <DropdownMenuItem onSelect={() => navigate("providers", { id: entry.provider_id })}>
            管理供应商 Key
          </DropdownMenuItem>
        ) : null}
      </DropdownMenu>
    </div>
  );
}

export function AccountTable({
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
}: AccountTableProps) {
  return (
    <div className="overflow-hidden rounded-panel border border-rule bg-panel shadow-[var(--shadow-deck)]">
      <div className="overflow-x-auto">
        <table className="min-w-full border-separate border-spacing-0 text-[13px]" aria-label="账号资源列表">
          <thead>
            <tr>
              <th scope="col" className="border-b border-rule bg-sunken px-3.5 py-2 text-left font-mono text-[11px] font-medium text-ink-3">
                资源 / 账号
              </th>
              <th scope="col" className="w-[136px] border-b border-rule bg-sunken px-3 py-2 text-left font-mono text-[11px] font-medium text-ink-3">
                状态
              </th>
              <th scope="col" className="min-w-[320px] border-b border-rule bg-sunken px-3 py-2 text-left font-mono text-[11px] font-medium text-ink-3">
                额度窗口 / 绑定模型
              </th>
              <th scope="col" className="w-[96px] border-b border-rule bg-sunken px-3 py-2 text-right font-mono text-[11px] font-medium text-ink-3">
                今日 / 统计
              </th>
              <th scope="col" className="w-[116px] border-b border-rule bg-sunken px-3 py-2 text-right font-mono text-[11px] font-medium text-ink-3">
                操作
              </th>
            </tr>
          </thead>
          <tbody>
            {items.map((item) => {
              const stripe = rowStripeClass(item);
              if (item.kind === "cpa") {
                const { instance, account } = item;
                const authIndex = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
                const status = statusBadge(account);
                const offset = Number(account.server_time_offset_ms) || 0;
                const thresholds = effectiveThresholds(settings, policies, "cpa_instance", instance.id);
                const resetInfo = resetInfoOf(instance, account);
                const busy = accountAction.startsWith(`${instance.id}:${authIndex}:`);
                return (
                  <tr
                    key={item.id}
                    tabIndex={0}
                    onClick={(e) => { if (!isInteractive(e.target)) onSelect(item); }}
                    onKeyDown={(e) => {
                      if (e.target !== e.currentTarget) return;
                      if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onSelect(item); }
                    }}
                    className={cn(
                      "cursor-pointer transition-colors hover:bg-hover focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus [&:last-child>td]:border-b-0",
                      stripe,
                    )}
                  >
                    <td className="max-w-[260px] border-b border-rule px-3.5 py-2.5 align-top">
                      <div className="flex items-start gap-2.5">
                        <ProviderIcon id={account.provider} baseUrl={instance.base_url} size={16} className="mt-0.5 shrink-0 text-ink-2" />
                        <div className="min-w-0 flex-1">
                          <div className="flex items-center gap-1.5">
                            <span className="truncate font-semibold text-ink" title={item.title}>{item.title}</span>
                            {resetInfo && (resetInfo.available_count ?? 0) > 0 ? (
                              <Badge tone="accent" className="shrink-0">
                                <Sparkles aria-hidden className="size-2.5" />
                                ×{resetInfo.available_count}
                              </Badge>
                            ) : null}
                          </div>
                          <div className="mt-0.5 flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[11px] text-ink-3">
                            <button
                              type="button"
                              className="truncate text-accent hover:underline"
                              title="前往订阅管理查看此实例"
                              onClick={() => navigate("subscriptions", { instance: instance.id })}
                            >
                              {instance.label || instance.id}
                            </button>
                            {account.plan ? <span>· {account.plan}</span> : account.provider ? <span>· {account.provider}</span> : null}
                            {account.email && account.email !== item.title ? (
                              <span className="truncate" title={account.email}>· {account.email}</span>
                            ) : null}
                          </div>
                        </div>
                      </div>
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      <div className="flex flex-col items-start gap-1">
                        <StatusDot tone={status.tone} size="sm" label={status.text} />
                        <SpeedBadge policy={account.service_tier_policy} />
                        {account.quota_exhausted ? <Badge tone="critical">额度用尽</Badge> : null}
                        {account.quota_below_floor ? <Badge tone="warn">低于底限</Badge> : null}
                      </div>
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      <QuotaBarList
                        account={account}
                        now={now}
                        offset={offset}
                        thresholds={thresholds}
                        prices={prices}
                        compact
                        maxRows={3}
                        emptyLabel={quotaHint(account)}
                      />
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      <TodayMetricCell item={item} prices={prices} />
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top" data-row-action>
                      <div className="flex items-center justify-end gap-1">
                        <Button size="sm" variant="ghost" onClick={() => onSelect(item)}>详情</Button>
                        <DropdownMenu
                          align="end"
                          trigger={
                            <IconButton aria-label={`${item.title} 的账号操作`} size="sm" loading={busy}>
                              <MoreHorizontal aria-hidden className="size-4" />
                            </IconButton>
                          }
                        >
                          <DropdownMenuItem onSelect={() => onEditAccountConfig(instance, account)}>账号配置</DropdownMenuItem>
                          <DropdownMenuItem onSelect={() => navigate("subscriptions", { instance: instance.id })}>
                            查看所属实例
                          </DropdownMenuItem>
                          <DropdownMenuSeparator />
                          <DropdownMenuItem
                            danger={!account.disabled}
                            disabled={Boolean(accountAction) || !authIndex || !account.name}
                            onSelect={() => onChangeAccountStatus(instance, account)}
                          >
                            {account.disabled ? "启用账号" : "停用账号"}
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            disabled={Boolean(accountAction) || !authIndex}
                            onSelect={() => onResetAccountRouting(instance, account)}
                          >
                            清除冷却
                          </DropdownMenuItem>
                        </DropdownMenu>
                      </div>
                    </td>
                  </tr>
                );
              }

              if (item.kind === "direct") {
                const { entry } = item;
                const subTarget = entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : "";
                const thresholds = effectiveThresholds(settings, policies, "subscription", subTarget);
                const freeze = entry.freeze;
                const tone = entry.ok === false || entry.error ? "critical" : freeze ? (freeze.trigger === "threshold" ? "warn" : "critical") : item.available ? "good" : "warn";
                const statusLabel = entry.ok === false || entry.error ? "读取失败" : freeze ? freezeTriggerText(freeze) : item.available ? "可用" : "耗尽";
                return (
                  <tr
                    key={item.id}
                    tabIndex={0}
                    onClick={(e) => { if (!isInteractive(e.target)) onSelect(item); }}
                    onKeyDown={(e) => {
                      if (e.target !== e.currentTarget) return;
                      if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onSelect(item); }
                    }}
                    className={cn(
                      "cursor-pointer transition-colors hover:bg-hover focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus [&:last-child>td]:border-b-0",
                      stripe,
                    )}
                  >
                    <td className="max-w-[260px] border-b border-rule px-3.5 py-2.5 align-top">
                      <div className="flex items-start gap-2.5">
                        <ProviderIcon id={entry.provider_id || entry.vendor} baseUrl={entry.base_url} size={16} className="mt-0.5 shrink-0 text-ink-2" />
                        <div className="min-w-0 flex-1">
                          <div className="truncate font-semibold text-ink" title={item.title}>{item.title}</div>
                          <div className="mt-0.5 flex flex-wrap items-center gap-x-1.5 text-[11px] text-ink-3">
                            <span className="font-mono text-ink-2">
                              {entry.key_name ? `${entry.provider_id} · ${entry.key_name}` : entry.provider_id}
                            </span>
                            <span>· 直接订阅</span>
                            {entry.plan ? <span>· {entry.plan}</span> : null}
                          </div>
                        </div>
                      </div>
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      <StatusDot tone={tone} size="sm" label={statusLabel} />
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      {entry.ok === false || entry.error ? (
                        <span className="text-meta text-critical-ink">{entry.error || "读取失败"}</span>
                      ) : (
                        <QuotaBarList
                          account={entry}
                          now={now}
                          thresholds={thresholds}
                          prices={prices}
                          compact
                          maxRows={3}
                          emptyLabel="上游未返回可读窗口"
                        />
                      )}
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      <TodayMetricCell item={item} prices={prices} />
                    </td>

                    <td className="border-b border-rule px-3 py-2.5 align-top">
                      <DirectSubActions
                        entry={entry}
                        releasingKey={releasingKey}
                        onSelect={() => onSelect(item)}
                        onReleaseFreeze={onReleaseFreeze}
                        onConfigurePolicy={onConfigurePolicy}
                      />
                    </td>
                  </tr>
                );
              }

              // 普通供应商 Key
              const { entry } = item;
              const freeze = entry.freeze;
              const keyId = freezeLookupKey(entry.provider_id, entry.key_name);
              const visibleModels = entry.models.slice(0, 3);
              const moreModels = entry.models.length - visibleModels.length;
              return (
                <tr
                  key={item.id}
                  tabIndex={0}
                  onClick={(e) => { if (!isInteractive(e.target)) onSelect(item); }}
                  onKeyDown={(e) => {
                    if (e.target !== e.currentTarget) return;
                    if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onSelect(item); }
                  }}
                  className={cn(
                    "cursor-pointer transition-colors hover:bg-hover focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus [&:last-child>td]:border-b-0",
                    stripe,
                  )}
                >
                  <td className="max-w-[260px] border-b border-rule px-3.5 py-2.5 align-top">
                    <div className="flex items-start gap-2.5">
                      <ProviderIcon id={entry.provider_id} baseUrl={undefined} size={16} className="mt-0.5 shrink-0 text-ink-2" />
                      <div className="min-w-0 flex-1">
                        <div className="truncate font-mono text-[13px] font-semibold text-ink" title={entry.key_name}>
                          {entry.key_name}
                        </div>
                        <div className="mt-0.5 flex items-center gap-1.5 text-[11px] text-ink-3">
                          <button
                            type="button"
                            className="text-accent hover:underline"
                            onClick={() => navigate("providers", { id: entry.provider_id })}
                          >
                            {entry.provider_id}
                          </button>
                          <span>· 供应商 Key</span>
                        </div>
                      </div>
                    </div>
                  </td>

                  <td className="border-b border-rule px-3 py-2.5 align-top">
                    <div className="flex flex-col items-start gap-1">
                      <StatusDot tone={entry.enabled ? "good" : "neutral"} size="sm" label={entry.enabled ? "已启用" : "已停用"} />
                      {freeze ? <Badge tone={freeze.trigger === "threshold" ? "warn" : "critical"}>{freezeTriggerText(freeze)}</Badge> : null}
                    </div>
                  </td>

                  <td className="border-b border-rule px-3 py-2.5 align-top">
                    {entry.models.length ? (
                      <div className="flex flex-wrap items-center gap-1">
                        {visibleModels.map((model) => (
                          <Badge key={model} tone="neutral">{model}</Badge>
                        ))}
                        {moreModels > 0 ? <Badge tone="neutral">+{moreModels}</Badge> : null}
                      </div>
                    ) : (
                      <span className="text-meta text-ink-3">尚未绑定模型</span>
                    )}
                  </td>

                  <td className="border-b border-rule px-3 py-2.5 align-top">
                    <TodayMetricCell item={item} prices={prices} />
                  </td>

                  <td className="border-b border-rule px-3 py-2.5 align-top" data-row-action>
                    <div className="flex items-center justify-end gap-1">
                      {freeze ? (
                        <Button size="sm" variant="secondary" loading={releasingKey === keyId} onClick={() => onReleaseFreeze(freeze)}>
                          解除冻结
                        </Button>
                      ) : (
                        <Button
                          size="sm"
                          variant="secondary"
                          disabled={!configRevision}
                          loading={togglingKey === keyId}
                          onClick={() => onToggleProviderKey(entry)}
                        >
                          {entry.enabled ? "停用" : "启用"}
                        </Button>
                      )}
                      <DropdownMenu
                        align="end"
                        trigger={
                          <IconButton aria-label={`${entry.key_name} 的操作`} size="sm">
                            <MoreHorizontal aria-hidden className="size-4" />
                          </IconButton>
                        }
                      >
                        <DropdownMenuItem onSelect={() => onSelect(item)}>查看详情</DropdownMenuItem>
                        <DropdownMenuItem onSelect={() => navigate("providers", { id: entry.provider_id })}>管理 Key</DropdownMenuItem>
                        {freeze ? (
                          <DropdownMenuItem disabled={!configRevision} onSelect={() => onToggleProviderKey(entry)}>
                            {entry.enabled ? "停用 Key" : "启用 Key"}
                          </DropdownMenuItem>
                        ) : null}
                      </DropdownMenu>
                    </div>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </div>
  );
}
