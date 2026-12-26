// 订阅管理 · Tab 1：账号与额度
// 实例级 4 格精简仪表带 + 复用 QuotaBar 轨道条的账号池表格；点击任意行原地呼出 L3 账号详情抽屉。

import { useState } from "react";
import { KeyRound, Sparkles } from "lucide-react";
import { ProviderIcon } from "@/lib/brand-icons";
import { formatCompact, formatCount, formatPercent } from "@/lib/format";
import { formatCost, type PriceIndex } from "@/lib/pricing";
import type { CPAAccount, CPAAccountInstance, QuotaFreezePolicy, SettingsData } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Empty } from "@/components/ui/Empty";
import { Input } from "@/components/ui/Input";
import { MetricCell, MetricStrip } from "@/components/ui/MetricStrip";
import { Segmented } from "@/components/ui/Segmented";
import { StatusDot } from "@/components/ui/StatusDot";
import { QuotaBarList } from "../accounts/quota-bar";
import { SpeedBadge } from "../accounts/cpa-account-config";
import { dedupeAccounts, poolCapacityFor, summarizeUsage } from "../accounts/usage-panel";
import {
  canUse,
  effectiveThresholds,
  needsAttention,
  quotaHint,
  statusBadge,
} from "../accounts/shared";

export interface InstanceAccountsTabProps {
  instance: CPAAccountInstance;
  now: number;
  settings?: SettingsData;
  policies?: QuotaFreezePolicy[];
  prices?: PriceIndex | null;
  onSelectAccount: (account: CPAAccount) => void;
  onGoUsage: () => void;
  onGoWorkerTab?: () => void;
}

export function InstanceAccountsTab({
  instance,
  now,
  settings,
  policies,
  prices,
  onSelectAccount,
  onGoUsage,
  onGoWorkerTab,
}: InstanceAccountsTabProps) {
  const [keyword, setKeyword] = useState("");
  const [statusFilter, setStatusFilter] = useState<"all" | "usable" | "attention">("all");

  const pool = instance.accounts ?? [];
  const uniquePool = dedupeAccounts(pool);
  const usable = pool.filter(canUse).length;
  const attention = pool.filter(needsAttention).length;
  const totalSuccess = pool.reduce((sum, a) => sum + (Number(a.success) || 0), 0);
  const totalCalls = pool.reduce((sum, a) => sum + (Number(a.failed) || 0), totalSuccess);

  const cap5h = poolCapacityFor(uniquePool, now, prices, "5h");
  const cap7d = poolCapacityFor(uniquePool, now, prices, "7d");
  const todayRecords = uniquePool.flatMap((a) => a.usage_today ?? []);
  const monthRecords = uniquePool.flatMap((a) => a.usage_month ?? []);
  const todaySum = todayRecords.length ? summarizeUsage(todayRecords, prices) : null;
  const monthSum = monthRecords.length ? summarizeUsage(monthRecords, prices) : null;

  const thresholds = effectiveThresholds(settings, policies, "cpa_instance", instance.id);
  const query = keyword.trim().toLowerCase();
  const rows = pool.filter((account) => {
    if (statusFilter === "usable" && !canUse(account)) return false;
    if (statusFilter === "attention" && !needsAttention(account)) return false;
    if (!query) return true;
    return [account.label, account.name, account.email, account.provider, account.plan, account.tier_id, account.project_id]
      .filter(Boolean).join(" ").toLowerCase().includes(query);
  });

  const capSummary = [
    cap5h.covered > 0 ? `5h ~${formatCompact(cap5h.tokens)}` : null,
    cap7d.covered > 0 ? `7d ~${formatCompact(cap7d.tokens)}` : null,
  ].filter(Boolean).join(" / ");
  const capCostHint = [
    cap5h.covered > 0 ? `5h ${formatCost(cap5h.cost)} (${cap5h.covered}/${cap5h.total})` : null,
    cap7d.covered > 0 ? `7d ${formatCost(cap7d.cost)} (${cap7d.covered}/${cap7d.total})` : null,
  ].filter(Boolean).join(" · ");

  return (
    <div className="space-y-3">
      <MetricStrip>
        <MetricCell
          label="可用账号"
          value={`${usable} / ${pool.length}`}
          hint={attention ? `${attention} 个需处理` : "账号池状态正常"}
          tone={instance.ok === false || (pool.length > 0 && usable === 0) ? "critical" : attention ? "warn" : "neutral"}
        />
        <MetricCell
          label="池预计剩余"
          value={capSummary || "—"}
          hint={capCostHint || "样本积累中或暂无容量估算"}
        />
        <MetricCell
          label="今日 / 本月等效"
          value={todaySum || monthSum ? `${todaySum?.display ?? "—"} / ${monthSum?.display ?? "—"}` : "—"}
          hint={
            todaySum || monthSum
              ? <button type="button" onClick={onGoUsage} className="text-accent hover:underline">查看完整用量构成 →</button>
              : instance.usage_status === "disabled"
                ? "未开启逐账号用量采集"
                : "暂无已采集用量"
          }
        />
        <MetricCell
          label="调度统计"
          value={totalCalls > 0 ? formatPercent(totalSuccess, totalCalls) : "—"}
          hint={totalCalls > 0 ? `累计 ${formatCount(totalCalls)} 次调用` : "暂无调用记录"}
        />
      </MetricStrip>

      <div className="flex flex-wrap items-center gap-2">
        <Input
          type="search"
          size="sm"
          className="w-[210px]"
          placeholder="搜索账号、邮箱或套餐…"
          aria-label="搜索实例内账号"
          value={keyword}
          onChange={(e) => setKeyword(e.target.value)}
        />
        <Segmented
          aria-label="筛选实例账号状态"
          value={statusFilter}
          onValueChange={(value) => setStatusFilter(value as "all" | "usable" | "attention")}
          options={[
            { value: "all", label: `全部 (${pool.length})` },
            { value: "usable", label: `可用 (${usable})` },
            { value: "attention", label: `需处理 (${attention})` },
          ]}
        />
        {instance.worker?.state === "running" && onGoWorkerTab ? (
          <div className="ml-auto flex items-center gap-1.5">
            <Button size="sm" variant="secondary" leadingIcon={<KeyRound aria-hidden className="size-3.5" />} onClick={onGoWorkerTab}>
              管理凭据
            </Button>
            <Button size="sm" variant="secondary" leadingIcon={<Sparkles aria-hidden className="size-3.5" />} onClick={onGoWorkerTab}>
              发现模型
            </Button>
          </div>
        ) : (
          <span className="ml-auto font-mono text-[11px] text-ink-3">显示 {rows.length} / {pool.length}</span>
        )}
      </div>

      {!rows.length ? (
        <div className="rounded-panel border border-rule bg-panel">
          <Empty
            title={pool.length ? "没有匹配的账号" : "这个实例上还没有账号"}
            description={pool.length
              ? "调整搜索词或状态筛选重试。"
              : instance.worker
                ? "启动实例后可在「凭据与模型」页签发起官方授权或导入 JSON 凭据。"
                : "请在外部 CPA 实例中接入账号凭据后刷新。"}
            action={pool.length
              ? <Button size="sm" variant="secondary" onClick={() => { setKeyword(""); setStatusFilter("all"); }}>重置筛选</Button>
              : instance.worker?.state === "running" && onGoWorkerTab
                ? <Button size="sm" variant="primary" onClick={onGoWorkerTab}>接入凭据</Button>
                : undefined}
          />
        </div>
      ) : (
        <div className="overflow-hidden rounded-panel border border-rule bg-panel">
          <div className="overflow-x-auto">
            <table className="min-w-full border-separate border-spacing-0 text-[13px]" aria-label={`${instance.label || instance.id} 账号列表`}>
              <thead>
                <tr>
                  <th scope="col" className="border-b border-rule bg-sunken px-3.5 py-2 text-left font-mono text-[11px] font-medium text-ink-3">订阅账号</th>
                  <th scope="col" className="w-[104px] border-b border-rule bg-sunken px-3 py-2 text-left font-mono text-[11px] font-medium text-ink-3">套餐</th>
                  <th scope="col" className="w-[120px] border-b border-rule bg-sunken px-3 py-2 text-left font-mono text-[11px] font-medium text-ink-3">状态</th>
                  <th scope="col" className="min-w-[260px] border-b border-rule bg-sunken px-3 py-2 text-left font-mono text-[11px] font-medium text-ink-3">剩余额度</th>
                  <th scope="col" className="w-[88px] border-b border-rule bg-sunken px-3 py-2 text-right font-mono text-[11px] font-medium text-ink-3">今日</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((account, index) => {
                  const status = statusBadge(account);
                  const title = account.label || account.name || account.email || "未命名账号";
                  const offset = Number(account.server_time_offset_ms) || 0;
                  const today = account.usage_today ? summarizeUsage([account.usage_today], prices) : null;
                  return (
                    <tr
                      key={`${account.auth_index ?? account.name}-${index}`}
                      tabIndex={0}
                      onClick={() => onSelectAccount(account)}
                      onKeyDown={(e) => {
                        if (e.target !== e.currentTarget) return;
                        if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onSelectAccount(account); }
                      }}
                      className="cursor-pointer transition-colors hover:bg-hover focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus [&:last-child>td]:border-b-0"
                    >
                      <td className="max-w-[230px] border-b border-rule px-3.5 py-2.5 align-top">
                        <div className="flex items-start gap-2">
                          <ProviderIcon id={account.provider} baseUrl={instance.base_url} size={15} className="mt-0.5 shrink-0 text-ink-2" />
                          <div className="min-w-0">
                            <div className="truncate font-medium text-ink" title={title}>{title}</div>
                            {account.email && account.email !== title ? (
                              <div className="truncate text-[11px] text-ink-3" title={account.email}>{account.email}</div>
                            ) : account.provider ? (
                              <div className="text-[11px] text-ink-3">{account.provider}</div>
                            ) : null}
                          </div>
                        </div>
                      </td>
                      <td className="border-b border-rule px-3 py-2.5 align-top">
                        {account.plan || account.tier_id ? (
                          <Badge tone="neutral">{account.plan || account.tier_id}</Badge>
                        ) : (
                          <span className="text-meta text-ink-3">—</span>
                        )}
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
                      <td className="border-b border-rule px-3 py-2.5 align-top text-right tabular-nums">
                        {today ? (
                          <>
                            <div className="font-mono text-[12px] font-semibold text-ink">{today.display}</div>
                            <div className="text-[11px] text-ink-3">{formatCount(today.requests)} 次</div>
                          </>
                        ) : (
                          <span className="font-mono text-meta text-ink-3">—</span>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </div>
  );
}
