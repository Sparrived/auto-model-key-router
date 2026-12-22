import { useRef, useState } from "react";
import { ChevronDown } from "lucide-react";
import { routeHash, useRoute } from "@/app/router";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { CopyChip } from "@/components/ui/CopyChip";
import { DropdownMenu, DropdownMenuItem } from "@/components/ui/DropdownMenu";
import { Empty } from "@/components/ui/Empty";
import { Input } from "@/components/ui/Input";
import { MetricCell, MetricStrip } from "@/components/ui/MetricStrip";
import { PageHeader } from "@/components/ui/PageHeader";
import { Panel } from "@/components/ui/Panel";
import { Segmented } from "@/components/ui/Segmented";
import { Skeleton } from "@/components/ui/Skeleton";
import { errorText, formatCount, formatDateTime, formatPercent } from "@/lib/format";
import { freezeLookupKey, freezeReasonText, freezeResetCountdown } from "@/lib/quota-freeze";
import type { CPAAccount, CPAAccountInstance } from "@/lib/types";
import { PoolUsage } from "../accounts/account-usage";
import { CPARuntimeConfigSheet } from "../accounts/cpa-runtime-config";
import { CreateWorker } from "../accounts/create-worker";
import { QuotaFreezePolicySheet } from "../accounts/quota-freeze-policy";
import { canUse, currentWindows, findAccountPolicy, isImageWindow, lowestRemaining, needsAttention, PolicyBadge, statusBadge, useAccountReport } from "../accounts/shared";
import { WorkerComponent } from "../accounts/worker-component";
import { WorkerControls } from "../accounts/worker-controls";
import { WorkerCredentials } from "../accounts/worker-credentials";
import { WorkerModels } from "../accounts/worker-models";
import { InstanceManager } from "./instance-manager";

function AccountSummary({ instance, accounts }: { instance: string; accounts: CPAAccount[] }) {
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-meta text-ink-2">
        <thead className="text-ink-3"><tr>
          {["订阅账号", "供应商", "套餐", "状态", "额度摘要"].map((title) => (
            <th key={title} className="whitespace-nowrap px-4 py-2 font-medium">{title}</th>
          ))}
        </tr></thead>
        <tbody className="divide-y divide-rule">
          {accounts.map((a, index) => {
            const status = statusBadge(a);
            const windows = currentWindows(a);
            const pools = new Map<string, number>();
            for (const w of windows) {
              const name = isImageWindow(w) ? "生图" : w.resource === "text" ? "文本" : "";
              if (w.remaining != null) pools.set(name, Math.min(pools.get(name) ?? 1, w.remaining));
            }
            const title = a.label || a.name || a.email || "未命名账号";
            const params = new URLSearchParams({ instance });
            if (a.auth_index != null && a.auth_index !== "") params.set("account", String(a.auth_index));
            const summary = (a.summary ?? []).map((m) => `${m.label || m.key || ""} ${m.value ?? "—"}${m.unit || m.currency || ""}`).join(" · ");
            return (
              <tr key={`${a.auth_index ?? a.name}-${index}`}>
                <td className="max-w-64 px-4 py-2">
                  <a className="block truncate font-medium text-accent hover:underline" title={title} href={routeHash("accounts", params)}>{title}</a>
                  {a.email && a.email !== title && <div className="truncate text-ink-3" title={a.email}>{a.email}</div>}
                </td>
                <td className="px-4 py-2">{a.provider || "—"}</td>
                <td className="px-4 py-2">{a.plan || a.tier_id || "—"}</td>
                <td className="px-4 py-2"><div className="flex flex-wrap gap-1">
                  <Badge tone={status.tone}>{status.text}</Badge>
                  {(a.quota_exhausted || lowestRemaining({ windows: a.windows }) === 0) && <Badge tone="critical">额度用尽</Badge>}
                  {a.quota_below_floor && <Badge tone="warn">低于底限</Badge>}
                </div></td>
                <td className="px-4 py-2 tabular-nums">
                  {Array.from(pools, ([name, left]) => <div key={name} className={left <= 0.2 ? "text-warn-ink" : "text-ink"}>
                    {name}{windows.length > pools.size ? "最低剩余" : "剩余"} {Math.floor(left * 100 + 1e-9)}%
                  </div>)}
                  {summary ? <div>{summary}</div> : pools.size === 0 && (a.quota_error ? "额度读取失败" : "—")}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

export default function SubscriptionsPage() {
  const { accountsQuery, report, policies, policyAvailable, freezeIndex, now, releasing, releaseFreeze } = useAccountReport();
  const target = useRoute().params.get("instance");
  const [keyword, setKeyword] = useState("");
  const [status, setStatus] = useState("all");
  const search = useRef<HTMLInputElement>(null);
  const [managing, setManaging] = useState(false);
  const [policyTarget, setPolicyTarget] = useState<CPAAccountInstance>();
  const [runtimeTarget, setRuntimeTarget] = useState<CPAAccountInstance>();
  const instances = (report?.instances ?? []).filter((item) => !target || item.id === target);
  const all = instances.flatMap((item) => item.accounts ?? []);
  const usableCount = all.filter(canUse).length;
  const query = keyword.trim().toLowerCase();
  // 搜索只收窄账号摘要；凭据操作、实例统计与冻结始终针对完整实例。
  const visible = instances.map((instance) => {
    const pool = instance.accounts ?? [];
    const matches = [instance.id, instance.label, instance.base_url, ...instance.linked_providers ?? []].join(" ").toLowerCase().includes(query);
    const rows = pool.filter((a) => {
      if (status === "usable" && !canUse(a)) return false;
      if (status === "attention" && !needsAttention(a)) return false;
      return matches || [a.label, a.name, a.email, a.provider, a.project_id, a.plan, a.tier_id].join(" ").toLowerCase().includes(query);
    });
    return { instance, rows, pool, matches };
  }).filter(({ rows, matches }) => rows.length || (status === "all" && matches));
  const shown = visible.reduce((sum, { rows }) => sum + rows.length, 0);
  const frozen = new Set(instances.flatMap((i) => (i.frozen_keys ?? []).map((f) => freezeLookupKey(f.provider_id, f.key_name))));
  const failed = instances.filter((i) => i.ok === false).length;
  async function refresh() {
    await accountsQuery.refetch();
    if (keyword.trim()) requestAnimationFrame(() => search.current?.focus());
  }

  return (
    <div className="flex min-w-0 flex-col gap-3">
      <PageHeader title="订阅管理" description="管理外部 CPA 和本机托管实例，查看订阅套餐与账号池用量。每 60 秒自动刷新。"
        actions={<>
          <Button size="sm" variant="secondary" loading={accountsQuery.isFetching} onClick={() => void refresh()}>刷新</Button>
          <Button size="sm" onClick={() => setManaging(true)}>管理实例</Button>
          <CreateWorker />
          <WorkerComponent />
        </>} />
      {accountsQuery.error && <Banner tone="critical" title="读取实例失败">{errorText(accountsQuery.error)}</Banner>}
      {target && <div className="flex flex-wrap items-center gap-3 text-meta text-ink-2">
        当前实例：{target}<a className="text-accent hover:underline" href={routeHash("subscriptions")}>查看全部实例</a>
      </div>}
      {accountsQuery.isPending && !report ? <Skeleton variant="table" className="h-32" /> : !instances.length ? (
        <Panel><Empty title={target ? "没有找到此实例" : "还没有 CPA 实例"}
          description={target ? "请检查实例 ID，或查看全部实例。" : "添加外部 CPA 地址和管理密钥，或新建一个本机托管实例。"}
          action={!target && <Button onClick={() => setManaging(true)}>添加实例</Button>} /></Panel>
      ) : <>
        <MetricStrip>
          <MetricCell label="CPA 实例" value={formatCount(instances.length)} hint={failed ? `${failed} 个实例读取失败` : "全部读取成功"} tone={failed ? "warn" : "neutral"} />
          <MetricCell label="可用账号" value={`${usableCount} / ${all.length}`} hint="不含已停用、冷却或额度耗尽的账号" />
          <MetricCell label="冻结 Key" value={formatCount(frozen.size)} hint="仅统计关联到当前实例的 Key" tone={frozen.size ? "critical" : "neutral"} />
        </MetricStrip>
        <div className="flex flex-wrap items-center gap-2 rounded-panel border border-rule bg-panel px-3.5 py-2.5 shadow-[var(--shadow-deck)]">
          <Input ref={search} type="search" size="sm" className="w-[240px]" placeholder="搜索实例、账号、邮箱、供应商或项目…"
            aria-label="搜索账号、邮箱、供应商或项目" value={keyword} onChange={(e) => setKeyword(e.target.value)} />
          <Segmented aria-label="筛选账号状态" value={status} onValueChange={setStatus} options={[
            { value: "all", label: `全部 (${all.length})` }, { value: "usable", label: `可用 (${usableCount})` },
            { value: "attention", label: `需处理 (${all.filter(needsAttention).length})` },
          ]} />
          <span className="ml-auto font-mono text-[11px] text-ink-3">显示 {shown} / {all.length} 个账号</span>
        </div>
        {!visible.length && <Panel><Empty title="没有找到匹配的实例或账号。"
          action={<Button size="sm" variant="secondary" onClick={() => { setKeyword(""); setStatus("all"); }}>重置筛选</Button>} /></Panel>}
        {visible.map(({ instance, pool, rows }) => {
          const totalSuccess = pool.reduce((sum, a) => sum + (Number(a.success) || 0), 0);
          const totalCalls = pool.reduce((sum, a) => sum + (Number(a.failed) || 0), totalSuccess);
          const offset = pool.find((a) => a.server_time_offset_ms !== undefined)?.server_time_offset_ms;
          const linked = instance.linked_providers ?? [];
          const policy = findAccountPolicy(policies, "cpa_instance", instance.id);
          const keys = instance.frozen_keys ?? [];
          const exhausted = instance.all_accounts_exhausted;
          const showFreeze = policy?.enabled !== false && (exhausted || instance.all_accounts_below_floor);
          return (
            <Panel key={instance.id} title={instance.label || instance.id} padding={false}
              description={`${instance.worker ? "本机托管" : "外部实例"} · ${instance.ok === false ? "暂时无法获取账号读数" : `${pool.filter(canUse).length} / ${pool.length} 个账号可用`}`}
              actions={<div className="flex flex-wrap items-center gap-2">
                {instance.ok === false && <Badge tone="critical">读取失败</Badge>}
                <a className="text-meta text-accent hover:underline" href={routeHash("accounts", new URLSearchParams({ instance: instance.id }))}>账号资源</a>
                <DropdownMenu align="end" trigger={<Button size="sm" variant="secondary" trailingIcon={<ChevronDown aria-hidden className="size-3.5" />}>实例操作</Button>}>
                  <DropdownMenuItem disabled={!!instance.worker} onSelect={() => setRuntimeTarget(instance)}>实例配置</DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => setPolicyTarget(instance)}>冻结规则</DropdownMenuItem>
                </DropdownMenu>
              </div>}>
              {instance.worker && <WorkerControls id={instance.id} worker={instance.worker} />}
              {instance.worker?.state === "running" && <div className="flex flex-wrap gap-2 border-b border-rule px-4 py-2">
                <WorkerCredentials id={instance.id} accounts={pool} />
                <WorkerModels id={instance.id} />
              </div>}
              <PoolUsage accounts={pool} status={instance.usage_status} now={now} />
              {instance.error && <div className="p-4"><Banner tone="critical">{instance.error}</Banner></div>}
              {(showFreeze || keys.length > 0) && <div className="border-b border-rule px-4 py-3">
                <Banner tone={exhausted ? "critical" : "warn"} title={showFreeze
                  ? `实例内全部账号额度均已${exhausted ? "用尽" : "低于冻结底限"}，已冻结指向该实例的 ${keys.length} 把 Key`
                  : `实例当前冻结 ${keys.length} 把 Key`}>
                  {keys.length ? <ul className="space-y-1.5">
                    {keys.map((item) => {
                      const id = freezeLookupKey(item.provider_id, item.key_name);
                      const detail = freezeIndex.get(id);
                      const countdown = detail && freezeResetCountdown(detail, now);
                      return <li key={id} className="flex flex-wrap items-center justify-between gap-2">
                        <span className="min-w-0 truncate font-mono text-[11px]" title={detail && freezeReasonText(detail)}>
                          {item.provider_id} · {item.key_name}
                          {countdown && <span className="ml-1.5 font-sans text-ink-3">（{countdown}）</span>}
                        </span>
                        <Button size="sm" variant="secondary" loading={releasing === id} onClick={() => void releaseFreeze(item)}>解冻</Button>
                      </li>;
                    })}
                  </ul> : <p>冻结明细还没回传，刷新一次即可看到逐把 Key。</p>}
                </Banner>
              </div>}
              <details className="border-b border-rule bg-sunken px-4 py-2.5 text-meta">
                <summary className="w-fit cursor-pointer text-ink-3">实例详情</summary>
                <div className="mt-3 grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                  <div className="min-w-0"><div className="text-ink-3">实例端点</div><div className="mt-1"><CopyChip text={instance.base_url || "-"} label="点击复制 CPA 实例地址" /></div></div>
                  <div><div className="text-ink-3">冻结策略</div><div className="mt-1"><PolicyBadge policy={policy} available={policyAvailable} /></div></div>
                  <div><div className="text-ink-3">关联供应商</div><div className="mt-1 text-ink">{linked.length ? `关联 ${linked.length} 个供应商（${linked.join("、")}）` : "未关联"}</div></div>
                  <div><div className="text-ink-3">调度统计</div><div className="mt-1 text-ink">{formatCount(totalCalls)} 次 · 成功率 {formatPercent(totalSuccess, totalCalls)}</div></div>
                  {offset !== undefined && <div><div className="text-ink-3">时钟同步</div><div className="mt-1 text-ink">{offset}ms（{Math.abs(offset) < 2000 ? "同步良好" : "时差较大"}）</div></div>}
                  {instance.observed_at && <div><div className="text-ink-3">CPA 观测时间</div><div className="mt-1 text-ink">{formatDateTime(instance.observed_at)}</div></div>}
                </div>
              </details>
              {rows.length ? <AccountSummary instance={instance.id} accounts={rows} /> : !instance.error && <div className="p-4"><Empty title="这个实例上还没有账号。" /></div>}
            </Panel>
          );
        })}
      </>}
      {managing && <InstanceManager close={() => setManaging(false)} />}
      {runtimeTarget && <CPARuntimeConfigSheet key={runtimeTarget.id} instance={runtimeTarget} open onOpenChange={(open) => { if (!open) setRuntimeTarget(undefined); }} />}
      {policyTarget && <QuotaFreezePolicySheet key={policyTarget.id} open scope="cpa_instance" target={policyTarget.id}
        title={`${policyTarget.label || policyTarget.id} · 冻结规则`} onOpenChange={(open) => { if (!open) setPolicyTarget(undefined); }} onSaved={() => setPolicyTarget(undefined)} />}
    </div>
  );
}
