// 订阅管理工作台（SplitView）：对齐「供应商 / 模型路由 / 任务路由」配置页范式。
// 左栏统一收容「本机托管 CPA / 外部 CPA / 直接订阅（自动发现）」三分组，底部收纳低频的 Worker 运行组件；
// 右栏以单行身份头 + 托管 4 步上线检查清单 + 4 个语义页签，彻底消灭 7 层纵向堆叠与分散弹窗。

import { useMemo, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Activity,
  ChevronRight,
  Cpu,
  ExternalLink,
  Play,
  Plus,
  RefreshCw,
  RotateCw,
  Server,
  Square,
  Wrench,
} from "lucide-react";
import { toast } from "sonner";
import { navigate, setParams, useRoute } from "@/app/router";
import { api, ApiError, request } from "@/lib/api";
import { ProviderIcon } from "@/lib/brand-icons";
import { errorText, formatDateTime } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import { freezeLookupKey } from "@/lib/quota-freeze";
import type {
  CPAAccount,
  CPAAccountInstance,
  CPAAccountsResponse,
  CPAResetCreditsInfo,
  CPAResetCreditsResponse,
  CPASubscription,
  CPAWorkerAction,
  CPAWorkerStatus,
  QuotaFreeze,
  QuotaFreezePolicy,
} from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { CopyChip } from "@/components/ui/CopyChip";
import { Dialog } from "@/components/ui/Dialog";
import { Empty } from "@/components/ui/Empty";
import { PageHeader } from "@/components/ui/PageHeader";
import { Panel } from "@/components/ui/Panel";
import { Skeleton } from "@/components/ui/Skeleton";
import { ListPane, ListPaneItem, SplitView } from "@/components/ui/SplitView";
import { StatusDot } from "@/components/ui/StatusDot";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/Tabs";
import { AccountDetailSheet, type DetailTarget } from "../accounts/account-detail-sheet";
import { CPAAccountConfigSheet } from "../accounts/cpa-account-config";
import { CPARuntimeConfigSheet } from "../accounts/cpa-runtime-config";
import { FreezeStrip } from "../accounts/freeze-strip";
import { useUsagePrices } from "../accounts/quota-forecast";
import { QuotaFreezePolicySheet } from "../accounts/quota-freeze-policy";
import {
  canUse,
  directSubscriptionOK,
  findAccountPolicy,
  lowestRemaining,
  useAccountReport,
} from "../accounts/shared";
import { UsagePanel } from "../accounts/usage-panel";
import { WorkerComponent } from "../accounts/worker-component";
import { AddInstanceSheet } from "./add-instance-sheet";
import { DirectSubDetail } from "./direct-sub-detail";
import { InstanceAccountsTab } from "./instance-accounts-tab";
import { InstanceConfigTab } from "./instance-config-tab";
import { InstanceWorkerTab } from "./instance-worker-tab";
import { WorkerReadiness } from "./worker-readiness";

const WORKER_STATE_TEXT: Record<CPAWorkerStatus["state"], { text: string; tone: "good" | "warn" | "critical" | "neutral" }> = {
  running: { text: "运行中", tone: "good" },
  starting: { text: "启动中", tone: "warn" },
  stopping: { text: "停止中", tone: "warn" },
  restarting: { text: "等待重启", tone: "warn" },
  stopped: { text: "已停止", tone: "neutral" },
  failed: { text: "异常", tone: "critical" },
  disabled: { text: "控制已禁用", tone: "neutral" },
};

const WORKER_ACTION_TEXT: Record<CPAWorkerAction, string> = {
  start: "启动",
  stop: "停止",
  restart: "重启",
};

function directKey(entry: CPASubscription, index: number): string {
  return entry.id || (entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : `sub-${index}`);
}

function resetInfoFor(
  data: CPAResetCreditsResponse | null,
  instance: CPAAccountInstance,
  account: CPAAccount,
): CPAResetCreditsInfo | null {
  if (!data) return null;
  const inst = (data.instances ?? []).find((e) => e.id === instance.id || (e.label && e.label === instance.label));
  if (!inst) return null;
  const auth = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
  return (inst.accounts ?? []).find((e) =>
    String(e.auth_index ?? "") === auth && (!account.provider || !e.provider || e.provider === account.provider),
  )?.reset_credits ?? null;
}

export default function SubscriptionsPage() {
  const client = useQueryClient();
  const confirm = useConfirm();
  const route = useRoute();
  const { accountsQuery, report, settings, policies, policyAvailable, freezeIndex, now, releasing, releaseFreeze,
    accountAction, setAccountAction, recheckQuota, reportReset } = useAccountReport();

  const instances = report?.instances ?? [];
  const subscriptions = report?.subscriptions ?? [];
  const hasWorkers = instances.some((item) => Boolean(item.worker));

  // 仅当存在托管实例时读取供应商清单，用于在上线检查清单第 4 步自动识别仍停用的 worker Key。
  const providersQuery = useQuery({
    queryKey: queryKeys.providers(),
    queryFn: () => api.providers(),
    enabled: hasWorkers,
    retry: false,
    refetchOnWindowFocus: false,
  });

  const [search, setSearch] = useState("");
  const [adding, setAdding] = useState(false);
  const [activeTab, setActiveTab] = useState("accounts");
  const [mobileDetail, setMobileDetail] = useState(false);

  const [runtimeTarget, setRuntimeTarget] = useState<CPAAccountInstance>();
  const [policyTarget, setPolicyTarget] = useState<{ scope: QuotaFreezePolicy["scope"]; target: string; title: string }>();
  const [detailAccount, setDetailAccount] = useState<{ instanceId: string; authIndex: string } | null>(null);
  const [accountConfigTarget, setAccountConfigTarget] = useState<{ instance: CPAAccountInstance; account: CPAAccount } | null>(null);

  // 托管进程动作与诊断
  const [workerPending, setWorkerPending] = useState<{ id: string; action: CPAWorkerAction } | null>(null);
  const [checkingDiag, setCheckingDiag] = useState(false);
  const [diagnostics, setDiagnostics] = useState<{
    id: string;
    worker: CPAWorkerStatus;
    healthy?: boolean;
    events: { at: string; message: string }[];
  } | null>(null);

  // 按需重置卡（在 L3 抽屉里触发）
  const [resetData, setResetData] = useState<CPAResetCreditsResponse | null>(null);
  const [resetHidden, setResetHidden] = useState(false);
  const [resetLoading, setResetLoading] = useState(false);

  // Worker 组件弹窗触发回调引用（供 AddInstanceSheet / WorkerReadiness 复用）
  const openComponentRef = useRef<(() => void) | null>(null);

  const routeInstance = route.params.get("instance") || "";
  const routeSub = route.params.get("sub") || "";

  const selectedInstance = useMemo(() => {
    if (routeSub) return null;
    if (routeInstance) return instances.find((i) => i.id === routeInstance) ?? null;
    return instances[0] ?? null;
  }, [instances, routeInstance, routeSub]);

  const selectedSub = useMemo(() => {
    if (selectedInstance) return null;
    if (routeSub) {
      return subscriptions.find((entry, idx) => directKey(entry, idx) === routeSub) ?? null;
    }
    return instances.length === 0 ? subscriptions[0] ?? null : null;
  }, [instances.length, routeSub, selectedInstance, subscriptions]);

  const needPrices = Boolean(selectedInstance?.accounts?.some((a) =>
    a.usage_today?.usage?.length || a.usage_month?.usage?.length || a.windows?.some((w) => w.forecast?.capacity?.status === "estimated"),
  ));
  const prices = useUsagePrices(needPrices);

  const query = search.trim().toLowerCase();
  const hostedInstances = instances.filter((i) => Boolean(i.worker)).filter((i) =>
    !query || [i.id, i.label, i.base_url, ...(i.linked_providers ?? []), ...(i.accounts ?? []).flatMap((a) => [a.label, a.name, a.email])]
      .filter(Boolean).join(" ").toLowerCase().includes(query),
  );
  const externalInstances = instances.filter((i) => !i.worker).filter((i) =>
    !query || [i.id, i.label, i.base_url, ...(i.linked_providers ?? []), ...(i.accounts ?? []).flatMap((a) => [a.label, a.name, a.email])]
      .filter(Boolean).join(" ").toLowerCase().includes(query),
  );
  const filteredSubs = subscriptions
    .map((entry, index) => ({ entry, key: directKey(entry, index) }))
    .filter(({ entry }) =>
      !query || [entry.vendor, entry.kind, entry.id, entry.provider_id, entry.key_name, entry.account, entry.plan]
        .filter(Boolean).join(" ").toLowerCase().includes(query),
    );

  function selectInstance(id: string, tab = "accounts") {
    setActiveTab(tab);
    setMobileDetail(true);
    setParams((p) => {
      p.set("instance", id);
      p.delete("sub");
      return p;
    });
  }

  function selectSubscription(key: string) {
    setMobileDetail(true);
    setParams((p) => {
      p.set("sub", key);
      p.delete("instance");
      return p;
    });
  }

  async function controlWorker(instanceId: string, action: CPAWorkerAction) {
    if (workerPending) return;
    const verb = WORKER_ACTION_TEXT[action];
    if (action !== "start") {
      const ok = await confirm({
        title: `${verb}托管实例？`,
        message: `${verb}本机实例 ${instanceId} 可能中断正在进行的请求，不会删除账号凭据。`,
        confirmLabel: `确认${verb}`,
        danger: true,
      });
      if (!ok) return;
    }
    setWorkerPending({ id: instanceId, action });
    const queryKey = queryKeys.cpaAccounts();
    try {
      const result = await api.controlCPAWorker(instanceId, action);
      client.setQueryData<CPAAccountsResponse>(queryKey, (old) => old && ({
        ...old,
        instances: old.instances?.map((entry) => entry.id === instanceId ? { ...entry, worker: result } : entry),
      }));
      if (result.state === "failed") {
        toast.error(result.error || `实例 ${instanceId} ${verb}失败`);
      } else {
        toast.success(`实例 ${instanceId} 已${verb}。`);
      }
    } catch (err) {
      toast.error(`${verb}实例 ${instanceId} 失败：${errorText(err)}`);
    } finally {
      await client.invalidateQueries({ queryKey });
      setWorkerPending(null);
    }
  }

  async function runDiagnostics(instanceId: string) {
    if (checkingDiag) return;
    setCheckingDiag(true);
    try {
      const data = await request<{ worker: CPAWorkerStatus; healthy?: boolean; events: { at: string; message: string }[] }>(
        `/api/cpa-instances/${encodeURIComponent(instanceId)}/worker/diagnostics`,
      );
      setDiagnostics({ id: instanceId, ...data });
    } catch (e) {
      toast.error(errorText(e));
    } finally {
      setCheckingDiag(false);
    }
  }

  async function changeAccountStatus(instance: CPAAccountInstance, account: CPAAccount) {
    const authIndex = String(account.auth_index ?? "");
    if (!authIndex || !account.name || accountAction) return;
    const disabled = !account.disabled;
    if (disabled) {
      const accepted = await confirm({
        title: "停用 CPA 账号",
        message: `将停用 ${account.label || account.name}。该账号会立即退出 CPA 自己的候选池；这不是 AMKR 的额度冻结，也不会修改 AMKR 的供应商 Key 配置。`,
        confirmLabel: "停用账号",
        danger: true,
      });
      if (!accepted) return;
    }
    setAccountAction(`${instance.id}:${authIndex}:status`);
    try {
      await api.setCPAAccountStatus(instance.id, authIndex, account.name, disabled);
      toast.success(disabled ? "CPA 账号已停用。" : "CPA 账号已启用。");
      await accountsQuery.refetch();
    } catch (error) {
      toast.error(`修改 CPA 账号状态失败：${errorText(error)}`);
    } finally {
      setAccountAction("");
    }
  }

  async function resetAccountRouting(instance: CPAAccountInstance, account: CPAAccount) {
    const authIndex = String(account.auth_index ?? "");
    if (!authIndex || accountAction) return;
    const accepted = await confirm({
      title: "清除 CPA 冷却与路由状态",
      message: `将仅清除 ${account.label || account.name || authIndex} 在 CPA 中的 quota/cooldown 路由状态。这不会解除 AMKR 额度冻结、不修改 AMKR 供应商 Key，也不会恢复上游真实额度；若上游仍限流，CPA 可能再次进入冷却。`,
      confirmLabel: "清除冷却状态",
      danger: true,
    });
    if (!accepted) return;
    setAccountAction(`${instance.id}:${authIndex}:reset`);
    try {
      await api.resetCPAAccountRouting(instance.id, authIndex);
      toast.success("CPA 冷却与路由状态已清除。");
      await accountsQuery.refetch();
    } catch (error) {
      toast.error(`清除 CPA 冷却状态失败：${errorText(error)}`);
    } finally {
      setAccountAction("");
    }
  }

  async function loadResetCredits() {
    if (resetLoading) return;
    setResetLoading(true);
    try {
      setResetData(await api.cpaResetCredits());
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) setResetHidden(true);
      else toast.error(`读取重置卡失败：${errorText(error)}`);
    } finally {
      setResetLoading(false);
    }
  }

  async function useResetCredit(instance: CPAAccountInstance, account: CPAAccount) {
    const ok = await confirm({
      title: "使用一张重置卡",
      message: `将为 ${account.label || account.name || "该账号"} 使用一张重置卡，默认使用最快过期的一张；确定继续吗？`,
      confirmLabel: "使用一张",
      danger: true,
    });
    if (!ok) return;
    setResetLoading(true);
    try {
      const result = await api.useCpaResetCredit({ instance: instance.id, authIndex: String(account.auth_index ?? "") });
      await Promise.all([api.cpaResetCredits().then(setResetData).catch(() => undefined), reportReset(result)]);
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) setResetHidden(true);
      else toast.error(`使用重置卡失败：${errorText(error)}`);
    } finally {
      setResetLoading(false);
    }
  }

  const activeDetailTarget: DetailTarget | null = useMemo(() => {
    if (!detailAccount) return null;
    const inst = instances.find((i) => i.id === detailAccount.instanceId);
    const acc = inst?.accounts?.find((a) => String(a.auth_index ?? "") === detailAccount.authIndex);
    return inst && acc ? { kind: "cpa", instance: inst, account: acc } : null;
  }, [detailAccount, instances]);

  // 当前选中实例的冻结记录集合（结合 freezeIndex 补齐完整 reason / expires_at）
  const instanceFreezes: QuotaFreeze[] = useMemo(() => {
    if (!selectedInstance) return [];
    const policy = findAccountPolicy(policies, "cpa_instance", selectedInstance.id);
    const keys = selectedInstance.frozen_keys ?? [];
    const showFreeze = policy?.enabled !== false && (selectedInstance.all_accounts_exhausted || selectedInstance.all_accounts_below_floor);
    if (!showFreeze && !keys.length) return [];
    return keys.map((item) => {
      const id = freezeLookupKey(item.provider_id, item.key_name);
      return freezeIndex.get(id) ?? {
        provider_id: item.provider_id,
        key_name: item.key_name,
        trigger: selectedInstance.all_accounts_exhausted ? "hard" : "threshold",
      };
    });
  }, [freezeIndex, policies, selectedInstance]);

  const selectedPolicy = selectedInstance
    ? findAccountPolicy(policies, "cpa_instance", selectedInstance.id)
    : selectedSub && selectedSub.provider_id && selectedSub.key_name
      ? findAccountPolicy(policies, "subscription", `${selectedSub.provider_id}/${selectedSub.key_name}`)
      : undefined;

  const isEmptyAll = !instances.length && !subscriptions.length;
  const effectiveTab = selectedInstance && !selectedInstance.worker && activeTab === "worker" ? "accounts" : activeTab;

  return (
    <div className="flex h-[calc(100dvh-9.5rem)] min-h-[460px] flex-col gap-3 md:h-[calc(100dvh-5.75rem)] md:min-h-[540px]">
      <PageHeader
        title="订阅管理"
        description="管理本机托管与外部 CPA 实例、授权凭据与订阅池冻结策略 · 每 60 秒自动刷新。"
        actions={
          <>
            <Button
              size="sm"
              variant="secondary"
              leadingIcon={<RefreshCw aria-hidden className="size-3.5" />}
              loading={accountsQuery.isFetching}
              onClick={() => void accountsQuery.refetch()}
            >
              刷新
            </Button>
            <Button
              size="sm"
              variant="primary"
              leadingIcon={<Plus aria-hidden className="size-4" />}
              onClick={() => setAdding(true)}
            >
              添加 CPA 实例
            </Button>
          </>
        }
      />

      {accountsQuery.error ? (
        <Banner tone="critical" title="读取实例与订阅失败">{errorText(accountsQuery.error)}</Banner>
      ) : null}

      {accountsQuery.isPending && !report ? (
        <Skeleton variant="table" className="h-48" />
      ) : isEmptyAll ? (
        <Panel>
          <Empty
            title="还没有接入 CPA 实例或订阅"
            description="点击「添加 CPA 实例」创建本机托管实例或接入外部 CPA；OpenCode Go、Command Code 等直接订阅在供应商页配置 Key 后会自动出现在这里。"
            action={
              <div className="flex flex-wrap items-center justify-center gap-2">
                <Button variant="primary" leadingIcon={<Plus aria-hidden className="size-4" />} onClick={() => setAdding(true)}>
                  添加 CPA 实例
                </Button>
                <Button variant="secondary" onClick={() => navigate("providers")}>前往供应商</Button>
                <WorkerComponent trigger={({ open, loading }) => {
                  openComponentRef.current = open;
                  return <Button loading={loading} onClick={open}>CPA Worker 运行组件</Button>;
                }} />
              </div>
            }
          />
        </Panel>
      ) : (
        <div className="min-h-0 flex-1 overflow-hidden rounded-panel border border-rule bg-panel shadow-[var(--shadow-deck)]">
          <SplitView
            listWidth={280}
            selected={mobileDetail}
            onBack={() => setMobileDetail(false)}
            list={
              <ListPane
                search={{ value: search, onChange: setSearch, placeholder: "搜索实例、订阅或供应商…" }}
                empty="没有匹配的实例或订阅"
                footer={
                  <WorkerComponent
                    trigger={({ loading, open }) => {
                      openComponentRef.current = open;
                      return (
                        <button
                          type="button"
                          disabled={loading}
                          onClick={open}
                          className="flex w-full items-center justify-between gap-2 rounded-control px-2 py-1.5 text-meta text-ink-2 transition-colors hover:bg-hover hover:text-ink"
                        >
                          <span className="inline-flex items-center gap-2 truncate">
                            <Wrench aria-hidden className="size-3.5 shrink-0 text-ink-3" />
                            <span className="truncate font-medium">CPA Worker 运行组件</span>
                          </span>
                          <ChevronRight aria-hidden className="size-3.5 shrink-0 text-ink-3" />
                        </button>
                      );
                    }}
                  />
                }
              >
                {hostedInstances.length ? (
                  <div className="mb-2">
                    <div className="px-2.5 pb-1 pt-2 font-mono text-[10px] font-medium uppercase tracking-wider text-ink-3">
                      本机托管 CPA ({hostedInstances.length})
                    </div>
                    {hostedInstances.map((inst) => {
                      const pool = inst.accounts ?? [];
                      const usable = pool.filter(canUse).length;
                      const stateMeta = inst.worker ? WORKER_STATE_TEXT[inst.worker.state] : { text: "未知", tone: "neutral" as const };
                      const frozenCount = inst.frozen_keys?.length ?? 0;
                      const notReady = inst.worker?.state !== "running" || pool.length === 0;
                      return (
                        <ListPaneItem
                          key={inst.id}
                          selected={selectedInstance?.id === inst.id}
                          onClick={() => selectInstance(inst.id)}
                          leading={<StatusDot tone={stateMeta.tone} size="sm" aria-label={stateMeta.text} />}
                          meta={
                            frozenCount > 0 ? (
                              <Badge tone="critical">冻结 {frozenCount}</Badge>
                            ) : notReady ? (
                              <span className="text-[11px] text-warn-ink">{inst.worker?.state === "running" ? "待接入" : stateMeta.text}</span>
                            ) : (
                              <span className="font-mono text-[11px] tabular-nums">{usable}/{pool.length}</span>
                            )
                          }
                        >
                          <div className="truncate font-medium">{inst.label || inst.id}</div>
                        </ListPaneItem>
                      );
                    })}
                  </div>
                ) : null}

                {externalInstances.length ? (
                  <div className="mb-2">
                    <div className="px-2.5 pb-1 pt-2 font-mono text-[10px] font-medium uppercase tracking-wider text-ink-3">
                      外部 CPA 实例 ({externalInstances.length})
                    </div>
                    {externalInstances.map((inst) => {
                      const pool = inst.accounts ?? [];
                      const usable = pool.filter(canUse).length;
                      const frozenCount = inst.frozen_keys?.length ?? 0;
                      const tone = inst.ok === false ? "critical" : frozenCount > 0 ? "warn" : "good";
                      return (
                        <ListPaneItem
                          key={inst.id}
                          selected={selectedInstance?.id === inst.id}
                          onClick={() => selectInstance(inst.id)}
                          leading={<StatusDot tone={tone} size="sm" aria-label={inst.ok === false ? "连接失败" : "正常"} />}
                          meta={
                            inst.ok === false ? (
                              <span className="text-[11px] text-critical-ink">失败</span>
                            ) : frozenCount > 0 ? (
                              <Badge tone="critical">冻结 {frozenCount}</Badge>
                            ) : (
                              <span className="font-mono text-[11px] tabular-nums">{usable}/{pool.length}</span>
                            )
                          }
                        >
                          <div className="truncate font-medium">{inst.label || inst.id}</div>
                        </ListPaneItem>
                      );
                    })}
                  </div>
                ) : null}

                {filteredSubs.length ? (
                  <div>
                    <div className="px-2.5 pb-1 pt-2 font-mono text-[10px] font-medium uppercase tracking-wider text-ink-3">
                      直接订阅 · 自动发现 ({filteredSubs.length})
                    </div>
                    {filteredSubs.map(({ entry, key }) => {
                      const lowest = lowestRemaining(entry);
                      const ok = directSubscriptionOK(entry);
                      return (
                        <ListPaneItem
                          key={key}
                          selected={selectedSub != null && directKey(selectedSub, subscriptions.indexOf(selectedSub)) === key}
                          onClick={() => selectSubscription(key)}
                          leading={<ProviderIcon id={entry.provider_id || entry.vendor} baseUrl={entry.base_url} size={15} className="text-ink-2" />}
                          meta={
                            entry.freeze ? (
                              <Badge tone={entry.freeze.trigger === "threshold" ? "warn" : "critical"}>冻结</Badge>
                            ) : lowest !== null ? (
                              <span className={`font-mono text-[11px] tabular-nums ${lowest <= 0.05 ? "text-critical-ink" : lowest <= 0.2 ? "text-warn-ink" : "text-ink-3"}`}>
                                {Math.floor(lowest * 100 + 1e-9)}%
                              </span>
                            ) : !ok ? (
                              <span className="text-[11px] text-critical-ink">异常</span>
                            ) : null
                          }
                        >
                          <div className="truncate font-medium">{entry.vendor || entry.kind || entry.id || "订阅"}</div>
                          {entry.provider_id ? (
                            <div className="truncate font-mono text-[10px] text-ink-3">
                              {entry.key_name ? `${entry.provider_id}/${entry.key_name}` : entry.provider_id}
                            </div>
                          ) : null}
                        </ListPaneItem>
                      );
                    })}
                  </div>
                ) : null}
              </ListPane>
            }
            detail={
              <div className="h-full overflow-y-auto bg-paper/40 p-4">
                {selectedInstance ? (
                  (() => {
                    const inst = selectedInstance;
                    const worker = inst.worker;
                    const stateMeta = worker ? WORKER_STATE_TEXT[worker.state] : null;
                    const canStart = worker && (worker.state === "stopped" || worker.state === "failed");
                    const canStop = worker && (worker.state === "running" || worker.state === "restarting");
                    const busyThis = workerPending?.id === inst.id;
                    const pool = inst.accounts ?? [];
                    const showFreezeTitle = selectedPolicy?.enabled !== false && (inst.all_accounts_exhausted || inst.all_accounts_below_floor)
                      ? `实例内全部账号额度均已${inst.all_accounts_exhausted ? "用尽" : "低于冻结底限"}，已冻结 ${instanceFreezes.length} 把关联 Key`
                      : `实例当前冻结 ${instanceFreezes.length} 把 Key`;

                    return (
                      <div className="space-y-4">
                        {/* 单行统一实例身份头（整合进程控制与快捷入口） */}
                        <div className="flex flex-wrap items-start justify-between gap-3 rounded-panel border border-rule bg-panel px-4 py-3.5 shadow-[var(--shadow-deck)]">
                          <div className="flex min-w-0 items-start gap-3">
                            <div className="flex size-9 shrink-0 items-center justify-center rounded-control border border-rule bg-sunken text-ink">
                              {worker ? <Cpu aria-hidden className="size-4" /> : <Server aria-hidden className="size-4" />}
                            </div>
                            <div className="min-w-0">
                              <div className="flex flex-wrap items-center gap-2">
                                <h2 className="truncate text-title font-semibold text-ink">{inst.label || inst.id}</h2>
                                <Badge tone="neutral">{worker ? "本机托管" : "外部实例"}</Badge>
                                {stateMeta ? (
                                  <Badge tone={stateMeta.tone} dot>
                                    {stateMeta.text}{worker?.pid ? ` · PID ${worker.pid}` : ""}
                                  </Badge>
                                ) : inst.ok === false ? (
                                  <Badge tone="critical" dot>读取失败</Badge>
                                ) : (
                                  <Badge tone="good" dot>已连接</Badge>
                                )}
                              </div>
                              <div className="mt-1.5 flex flex-wrap items-center gap-x-2.5 gap-y-1 text-meta text-ink-3">
                                <CopyChip text={inst.base_url || "-"} label="复制实例地址" />
                                {(inst.linked_providers ?? []).map((pid) => (
                                  <button
                                    key={pid}
                                    type="button"
                                    onClick={() => navigate("providers", { id: pid })}
                                    className="inline-flex items-center gap-1 text-[11px] text-accent hover:underline"
                                  >
                                    <span>关联 {pid}</span>
                                    <ExternalLink aria-hidden className="size-2.5" />
                                  </button>
                                ))}
                                <button
                                  type="button"
                                  onClick={() => navigate("accounts", { instance: inst.id })}
                                  className="inline-flex items-center gap-1 text-[11px] text-ink-2 hover:text-ink hover:underline"
                                >
                                  <span>在账号资源页监控</span>
                                  <ExternalLink aria-hidden className="size-2.5" />
                                </button>
                              </div>
                            </div>
                          </div>

                          {/* 托管进程控制组 / 外部快捷动作 */}
                          <div className="flex flex-wrap items-center gap-1.5">
                            {worker ? (
                              <>
                                {canStart || worker.state === "disabled" || worker.state === "starting" ? (
                                  <Button
                                    size="sm"
                                    variant="primary"
                                    leadingIcon={<Play aria-hidden className="size-3.5" />}
                                    disabled={busyThis || !canStart}
                                    loading={busyThis && workerPending?.action === "start"}
                                    onClick={() => void controlWorker(inst.id, "start")}
                                  >
                                    启动
                                  </Button>
                                ) : null}
                                {canStop || worker.state === "disabled" || worker.state === "stopping" ? (
                                  <>
                                    <Button
                                      size="sm"
                                      variant="secondary"
                                      leadingIcon={<RotateCw aria-hidden className="size-3.5" />}
                                      disabled={busyThis || !canStop}
                                      loading={busyThis && workerPending?.action === "restart"}
                                      onClick={() => void controlWorker(inst.id, "restart")}
                                    >
                                      重启
                                    </Button>
                                    <Button
                                      size="sm"
                                      variant="danger-ghost"
                                      leadingIcon={<Square aria-hidden className="size-3.5" />}
                                      disabled={busyThis || !canStop}
                                      loading={busyThis && workerPending?.action === "stop"}
                                      onClick={() => void controlWorker(inst.id, "stop")}
                                    >
                                      停止
                                    </Button>
                                  </>
                                ) : null}
                                <Button
                                  size="sm"
                                  variant="secondary"
                                  leadingIcon={<Activity aria-hidden className="size-3.5" />}
                                  disabled={worker.state === "disabled"}
                                  loading={checkingDiag}
                                  onClick={() => void runDiagnostics(inst.id)}
                                >
                                  诊断
                                </Button>
                              </>
                            ) : (
                              <Button size="sm" variant="secondary" onClick={() => setRuntimeTarget(inst)}>
                                实例配置
                              </Button>
                            )}
                          </div>
                        </div>

                        {worker?.error ? <Banner tone="critical" title="托管进程异常">{worker.error}</Banner> : null}
                        {inst.error ? <Banner tone="critical" title="读取实例失败">{inst.error}</Banner> : null}

                        {/* 托管 4 步上线检查清单（全部就绪后自动隐藏） */}
                        {worker ? (
                          <WorkerReadiness
                            instance={inst}
                            providers={providersQuery.data?.providers ?? []}
                            providerRevision={providersQuery.data?.config_revision}
                            starting={busyThis && workerPending?.action === "start"}
                            onStart={() => void controlWorker(inst.id, "start")}
                            onGoCredentials={() => setActiveTab("worker")}
                            onGoModels={() => setActiveTab("worker")}
                            onOpenComponent={() => openComponentRef.current?.()}
                          />
                        ) : null}

                        {/* 实例级冻结横条 */}
                        <FreezeStrip
                          freezes={instanceFreezes}
                          now={now}
                          releasingKey={releasing}
                          onRelease={(freeze) => void releaseFreeze(freeze)}
                          title={showFreezeTitle}
                        />

                        {/* 4 个语义清晰的页签 */}
                        <Tabs value={effectiveTab} onValueChange={setActiveTab}>
                          <TabsList aria-label="实例工作区页签" className="max-w-full overflow-x-auto">
                            <TabsTrigger value="accounts" className="shrink-0 whitespace-nowrap">账号与额度 ({pool.length})</TabsTrigger>
                            <TabsTrigger value="usage" className="shrink-0 whitespace-nowrap">用量与容量</TabsTrigger>
                            {worker ? <TabsTrigger value="worker" className="shrink-0 whitespace-nowrap">凭据与模型</TabsTrigger> : null}
                            <TabsTrigger value="config" className="shrink-0 whitespace-nowrap">配置与策略</TabsTrigger>
                          </TabsList>

                          <TabsContent value="accounts">
                            <InstanceAccountsTab
                              instance={inst}
                              now={now}
                              settings={settings}
                              policies={policies}
                              prices={prices.data}
                              onSelectAccount={(account) => setDetailAccount({ instanceId: inst.id, authIndex: String(account.auth_index ?? "") })}
                              onGoUsage={() => setActiveTab("usage")}
                              onGoWorkerTab={worker ? () => setActiveTab("worker") : undefined}
                            />
                          </TabsContent>

                          <TabsContent value="usage">
                            <UsagePanel
                              accounts={pool}
                              now={now}
                              status={inst.usage_status}
                              pool
                              onEnableCollection={() => setActiveTab("config")}
                            />
                          </TabsContent>

                          {worker ? (
                            <TabsContent value="worker">
                              <InstanceWorkerTab
                                key={inst.id}
                                instance={inst}
                                starting={busyThis && workerPending?.action === "start"}
                                restarting={busyThis && workerPending?.action === "restart"}
                                onStart={() => void controlWorker(inst.id, "start")}
                                onRestart={() => void controlWorker(inst.id, "restart")}
                              />
                            </TabsContent>
                          ) : null}

                          <TabsContent value="config">
                            <InstanceConfigTab
                              key={inst.id}
                              instance={inst}
                              settings={settings}
                              policy={selectedPolicy}
                              policyAvailable={policyAvailable}
                              onOpenPolicy={() => setPolicyTarget({
                                scope: "cpa_instance",
                                target: inst.id,
                                title: `${inst.label || inst.id} · 冻结规则`,
                              })}
                              onOpenRuntimeConfig={() => setRuntimeTarget(inst)}
                              onRemoved={() => {
                                setParams((p) => { p.delete("instance"); return p; }, { replace: true });
                                setMobileDetail(false);
                              }}
                            />
                          </TabsContent>
                        </Tabs>
                      </div>
                    );
                  })()
                ) : selectedSub ? (
                  <DirectSubDetail
                    entry={selectedSub}
                    now={now}
                    settings={settings}
                    policy={selectedPolicy}
                    policyAvailable={policyAvailable}
                    releasingKey={releasing}
                    onReleaseFreeze={(freeze) => void releaseFreeze(freeze)}
                    onOpenPolicy={() => {
                      if (!selectedSub.provider_id || !selectedSub.key_name) return;
                      const target = `${selectedSub.provider_id}/${selectedSub.key_name}`;
                      setPolicyTarget({
                        scope: "subscription",
                        target,
                        title: `${selectedSub.vendor || selectedSub.id || target} · 冻结规则`,
                      });
                    }}
                  />
                ) : (
                  <Panel>
                    <Empty
                      title={routeInstance ? `没有找到实例 ${routeInstance}` : "请从左侧选择一个实例或订阅"}
                      description={routeInstance ? "请检查实例 ID，或从左侧目录选择其它实例。" : "选中后可查看账号额度、用量构成、凭据导入与实例配置。"}
                      action={routeInstance ? (
                        <Button size="sm" variant="secondary" onClick={() => setParams((p) => { p.delete("instance"); return p; })}>
                          查看全部实例
                        </Button>
                      ) : undefined}
                    />
                  </Panel>
                )}
              </div>
            }
          />
        </div>
      )}

      {/* 统一添加 CPA 实例抽屉 */}
      <AddInstanceSheet
        open={adding}
        onOpenChange={setAdding}
        onCreated={(id) => selectInstance(id, "accounts")}
        onOpenComponent={() => openComponentRef.current?.()}
      />

      {/* 复用 L3 账号详情抽屉 */}
      <AccountDetailSheet
        target={activeDetailTarget}
        open={Boolean(activeDetailTarget)}
        onOpenChange={(open) => { if (!open) setDetailAccount(null); }}
        now={now}
        settings={settings}
        policies={policies}
        policyAvailable={policyAvailable}
        from="subscriptions"
        configRevision={report?.config_revision}
        releasingKey={releasing}
        onReleaseFreeze={(freeze) => void releaseFreeze(freeze)}
        accountAction={accountAction}
        onChangeAccountStatus={(inst, acc) => void changeAccountStatus(inst, acc)}
        onResetAccountRouting={(inst, acc) => void resetAccountRouting(inst, acc)}
        resetInfo={activeDetailTarget?.kind === "cpa" ? resetInfoFor(resetData, activeDetailTarget.instance, activeDetailTarget.account) : null}
        resetHidden={resetHidden}
        resetLoading={resetLoading}
        onLoadResetCredits={() => void loadResetCredits()}
        onRecheckQuota={recheckQuota}
        onUseResetCredit={(inst, acc) => void useResetCredit(inst, acc)}
      />

      {accountConfigTarget ? (
        <CPAAccountConfigSheet
          key={`${accountConfigTarget.instance.id}:${String(accountConfigTarget.account.auth_index ?? "")}`}
          instance={accountConfigTarget.instance}
          account={accountConfigTarget.account}
          open
          onOpenChange={(open) => { if (!open) setAccountConfigTarget(null); }}
        />
      ) : null}

      {runtimeTarget ? (
        <CPARuntimeConfigSheet
          key={runtimeTarget.id}
          instance={runtimeTarget}
          open
          onOpenChange={(open) => { if (!open) setRuntimeTarget(undefined); }}
        />
      ) : null}

      {policyTarget ? (
        <QuotaFreezePolicySheet
          key={`${policyTarget.scope}:${policyTarget.target}`}
          open
          scope={policyTarget.scope}
          target={policyTarget.target}
          title={policyTarget.title}
          onOpenChange={(open) => { if (!open) setPolicyTarget(undefined); }}
          onSaved={() => setPolicyTarget(undefined)}
        />
      ) : null}

      {diagnostics ? (
        <Dialog
          open
          title={`运行诊断 · ${diagnostics.id}`}
          description="仅检查本机进程身份和响应，不发起推理。保留最近 50 条运行事件。"
          onOpenChange={(open) => { if (!open) setDiagnostics(null); }}
          footer={
            <>
              <Button size="sm" variant="secondary" loading={checkingDiag} onClick={() => void runDiagnostics(diagnostics.id)}>
                重新检查
              </Button>
              <Button size="sm" variant="primary" onClick={() => setDiagnostics(null)}>关闭</Button>
            </>
          }
        >
          <div className="space-y-3">
            <div className="flex flex-wrap items-center gap-2 rounded-control bg-sunken px-3 py-2 text-meta">
              <Badge tone={WORKER_STATE_TEXT[diagnostics.worker.state].tone} dot>
                {WORKER_STATE_TEXT[diagnostics.worker.state].text}
              </Badge>
              {diagnostics.healthy != null ? (
                <span className={diagnostics.healthy ? "text-good-ink" : "text-critical-ink"}>
                  {diagnostics.healthy ? "身份验证通过" : "无响应或身份不匹配"}
                </span>
              ) : null}
            </div>
            {diagnostics.events.length ? (
              <ol className="max-h-72 space-y-1.5 overflow-auto rounded-control border border-rule bg-panel p-2.5 text-meta tabular-nums">
                {diagnostics.events.map((event, idx) => (
                  <li key={idx} className="flex gap-2">
                    <time className="shrink-0 font-mono text-[11px] text-ink-3">{formatDateTime(event.at)}</time>
                    <span className="min-w-0 break-words text-ink-2">{event.message}</span>
                  </li>
                ))}
              </ol>
            ) : (
              <p className="text-meta text-ink-3">暂无运行事件。</p>
            )}
          </div>
        </Dialog>
      ) : null}
    </div>
  );
}
