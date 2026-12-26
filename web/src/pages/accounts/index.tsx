// 账号资源监控页：回答「现在各账号/Key 还有多少额度、谁告警/被冻结、如何立刻止损？」。
// 默认高密度监控表（紧急度优先排序），可一键切换紧凑卡片视图；所有冻结均在顶部快速处置条可解冻，
// 详细预测、用量、历史回测、重置卡与诊断信息统一收进右侧 L3 详情抽屉，不污染主屏。

import { useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { LayoutGrid, List, MoreHorizontal, RefreshCw, SlidersHorizontal, Sparkles, X } from "lucide-react";
import { toast } from "sonner";
import { navigate, setParams, useRoute } from "@/app/router";
import { api, ApiError } from "@/lib/api";
import { errorText, formatCount } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import { freezeLookupKey } from "@/lib/quota-freeze";
import type {
  CPAAccount,
  CPAAccountInstance,
  CPAResetCreditsInfo,
  CPAResetCreditsResponse,
  ProviderAccountResource,
  QuotaFreezePolicy,
} from "@/lib/types";
import { Banner } from "@/components/ui/Banner";
import { Button, IconButton } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { DropdownMenu, DropdownMenuItem } from "@/components/ui/DropdownMenu";
import { Empty } from "@/components/ui/Empty";
import { Input } from "@/components/ui/Input";
import { MetricCell, MetricStrip } from "@/components/ui/MetricStrip";
import { PageHeader } from "@/components/ui/PageHeader";
import { Panel } from "@/components/ui/Panel";
import { Segmented } from "@/components/ui/Segmented";
import { Select } from "@/components/ui/Select";
import { Skeleton } from "@/components/ui/Skeleton";
import { AccountCardGrid } from "./account-card-compact";
import { AccountDetailSheet, type DetailTarget } from "./account-detail-sheet";
import { AccountTable } from "./account-table";
import { CPAAccountConfigSheet } from "./cpa-account-config";
import { FreezeStrip } from "./freeze-strip";
import { useUsagePrices } from "./quota-forecast";
import { QuotaFreezeConfigSheet } from "./quota-freeze-config";
import { QuotaFreezePolicySheet } from "./quota-freeze-policy";
import {
  type AccountResourceItem,
  canUse,
  compareResourceUrgency,
  directSubscriptionOK,
  lowestRemaining,
  needsAttention,
  useAccountReport,
} from "./shared";

type StatusFilter = "all" | "usable" | "attention";
type SourceFilter = "all" | "cpa" | "direct" | "key";
type SortMode = "urgency" | "lowest" | "name";
type ViewMode = "table" | "cards";

interface PolicyTarget {
  scope: QuotaFreezePolicy["scope"];
  target: string;
  title: string;
}

interface AccountConfigTarget {
  instance: CPAAccountInstance;
  account: CPAAccount;
}

const VIEW_STORAGE_KEY = "amkr.accounts.view";

function loadViewMode(): ViewMode {
  try {
    return localStorage.getItem(VIEW_STORAGE_KEY) === "cards" ? "cards" : "table";
  } catch {
    return "table";
  }
}

function resetInfoFor(
  data: CPAResetCreditsResponse | null,
  instance: CPAAccountInstance,
  account: CPAAccount,
): CPAResetCreditsInfo | null {
  if (!data) return null;
  const instanceEntry = (data.instances ?? []).find((entry) =>
    entry.id === instance.id || (entry.label && entry.label === instance.label),
  );
  if (!instanceEntry) return null;
  const authIndex = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
  const accountEntry = (instanceEntry.accounts ?? []).find((entry) => {
    if (String(entry.auth_index ?? "") !== authIndex) return false;
    if (account.provider && entry.provider && entry.provider !== account.provider) return false;
    return true;
  });
  return accountEntry?.reset_credits ?? null;
}

function formatThresholdTag(fiveHour?: number, sevenDay?: number): string {
  const parts: string[] = [];
  if (fiveHour && fiveHour > 0) parts.push(`5h ${Math.round(fiveHour * 1000) / 10}%`);
  if (sevenDay && sevenDay > 0) parts.push(`7d ${Math.round(sevenDay * 1000) / 10}%`);
  return parts.length ? ` · ${parts.join(" / ")}` : "";
}

export default function AccountsPage() {
  const confirm = useConfirm();
  const client = useQueryClient();
  const { accountsQuery, report, settings, policies, policyAvailable, freezes, now, releasing, releaseFreeze,
    accountAction, setAccountAction, recheckQuota, reportReset } = useAccountReport();
  const route = useRoute();
  const instanceID = route.params.get("instance") || "";
  const accountID = instanceID ? route.params.get("account") : null;

  const [source, setSource] = useState<SourceFilter>("all");
  const [keyword, setKeyword] = useState("");
  const [statusFilter, setStatusFilter] = useState<StatusFilter>("all");
  const [sortMode, setSortMode] = useState<SortMode>("urgency");
  const [viewMode, setViewMode] = useState<ViewMode>(loadViewMode);
  const searchRef = useRef<HTMLInputElement>(null);

  const [detailKey, setDetailKey] = useState<string | null>(null);
  const [configOpen, setConfigOpen] = useState(false);
  const [policyTarget, setPolicyTarget] = useState<PolicyTarget | null>(null);
  const [accountConfigTarget, setAccountConfigTarget] = useState<AccountConfigTarget | null>(null);
  const [togglingKey, setTogglingKey] = useState<string | null>(null);

  const [resetData, setResetData] = useState<CPAResetCreditsResponse | null>(null);
  const [resetHidden, setResetHidden] = useState(false);
  const [resetLoading, setResetLoading] = useState(false);
  const [resetError, setResetError] = useState("");

  function changeView(next: string) {
    const mode: ViewMode = next === "cards" ? "cards" : "table";
    setViewMode(mode);
    try { localStorage.setItem(VIEW_STORAGE_KEY, mode); } catch { /* ignore */ }
  }

  function clearTarget() {
    if (instanceID) setParams((p) => { p.delete("instance"); p.delete("account"); });
  }

  const instances = report?.instances ?? [];
  const subscriptions = report?.subscriptions ?? [];
  const keys = report?.provider_keys ?? [];
  const guard = report?.guard;
  const readableInstances = instances.filter((i) => i.ok !== false);

  const allItems = useMemo<AccountResourceItem[]>(() => {
    const cpaItems: AccountResourceItem[] = readableInstances.flatMap((instance) => {
      const instanceFrozen = (instance.frozen_keys?.length ?? 0) > 0;
      return (instance.accounts ?? []).map((account, index) => {
        const authIndex = account.auth_index === undefined || account.auth_index === null ? "" : String(account.auth_index);
        const title = account.label || account.name || account.email || "未命名账号";
        const available = canUse(account);
        const attention = needsAttention(account);
        const lowest = account.quota_exhausted ? 0 : lowestRemaining(account);
        const frozen = Boolean(instanceFrozen && (account.quota_exhausted || account.quota_below_floor));
        const disabled = Boolean(account.disabled);
        const urgency = frozen || account.quota_exhausted || lowest === 0
          ? 0
          : attention && !disabled
            ? 1
            : disabled
              ? 4
              : lowest !== null
                ? 2
                : 3;
        return {
          id: `cpa:${instance.id}:${authIndex || index}`,
          kind: "cpa",
          instance,
          account,
          title,
          available,
          attention,
          lowest,
          frozen,
          disabled,
          urgency,
          searchText: [
            instance.id, instance.label, account.name, account.label, account.email,
            account.provider, account.project_id, account.note, account.plan, account.tier_id,
            ...(instance.linked_providers ?? []),
          ].filter(Boolean).join(" ").toLowerCase(),
        };
      });
    });

    const directItems: AccountResourceItem[] = subscriptions.map((entry, index) => {
      const title = entry.vendor || entry.kind || entry.id || "直接订阅";
      const available = directSubscriptionOK(entry);
      const lowest = lowestRemaining(entry);
      const frozen = Boolean(entry.freeze);
      const attention = !available || (lowest !== null && lowest <= 0.2);
      const urgency = frozen || lowest === 0 || entry.ok === false || entry.error
        ? 0
        : attention
          ? 1
          : lowest !== null
            ? 2
            : 3;
      return {
        id: `direct:${entry.id || `${entry.provider_id ?? ""}/${entry.key_name ?? index}`}`,
        kind: "direct",
        entry,
        title,
        available,
        attention,
        lowest,
        frozen,
        disabled: false,
        urgency,
        searchText: [entry.vendor, entry.kind, entry.id, entry.provider_id, entry.key_name, entry.account, entry.plan, entry.tier_id]
          .filter(Boolean).join(" ").toLowerCase(),
      };
    });

    const keyItems: AccountResourceItem[] = keys.map((entry) => {
      const frozen = Boolean(entry.freeze);
      const available = entry.enabled && !frozen;
      const attention = !entry.enabled || frozen;
      const urgency = frozen ? 0 : entry.enabled ? 3 : 4;
      return {
        id: `key:${freezeLookupKey(entry.provider_id, entry.key_name)}`,
        kind: "key",
        entry,
        title: entry.key_name,
        available,
        attention,
        lowest: null,
        frozen,
        disabled: !entry.enabled,
        urgency,
        searchText: [entry.provider_id, entry.key_name, ...entry.models].filter(Boolean).join(" ").toLowerCase(),
      };
    });

    return [...cpaItems, ...directItems, ...keyItems];
  }, [keys, readableInstances, subscriptions]);

  const needPrices = useMemo(() => allItems.some((item) =>
    (item.kind === "cpa" && Boolean(item.account.usage_today?.usage?.length || item.account.windows?.some((w) => w.forecast?.capacity?.status === "estimated")))
    || (item.kind === "direct" && Boolean(item.entry.windows?.some((w) => w.forecast?.capacity?.status === "estimated"))),
  ), [allItems]);
  const prices = useUsagePrices(needPrices);

  const usableCount = allItems.filter((item) => item.available).length;
  const attentionCount = allItems.filter((item) => item.attention).length;
  const alertCount = allItems.filter((item) => item.lowest !== null && item.lowest <= 0.2).length;
  const drainedCount = allItems.filter((item) => item.lowest === 0).length;
  const cpaCount = allItems.filter((item) => item.kind === "cpa").length;
  const directCount = allItems.filter((item) => item.kind === "direct").length;
  const keyCount = allItems.filter((item) => item.kind === "key").length;
  const hasResetEligible = allItems.some((item) =>
    item.kind === "cpa" && ["codex", "claude"].includes(String(item.account.provider || "").toLowerCase()),
  );

  const shown = useMemo(() => {
    const query = keyword.trim().toLowerCase();
    const filtered = allItems.filter((item) => {
      if (instanceID) {
        if (item.kind !== "cpa" || item.instance.id !== instanceID) return false;
        if (accountID !== null && accountID !== "" && String(item.account.auth_index ?? "") !== accountID) return false;
      } else if (source !== "all" && item.kind !== source) {
        return false;
      }
      if (statusFilter === "usable" && !item.available) return false;
      if (statusFilter === "attention" && !item.attention) return false;
      if (query && !item.searchText.includes(query)) return false;
      return true;
    });

    return [...filtered].sort((a, b) => {
      if (sortMode === "urgency") return compareResourceUrgency(a, b);
      if (sortMode === "lowest") {
        const al = a.lowest ?? 2;
        const bl = b.lowest ?? 2;
        if (al !== bl) return al - bl;
        return a.title.localeCompare(b.title, "zh-CN", { numeric: true, sensitivity: "base" });
      }
      return a.title.localeCompare(b.title, "zh-CN", { numeric: true, sensitivity: "base" });
    });
  }, [accountID, allItems, instanceID, keyword, sortMode, source, statusFilter]);

  const activeDetailItem = useMemo(
    () => (detailKey ? allItems.find((item) => item.id === detailKey) ?? null : null),
    [allItems, detailKey],
  );
  const detailTarget: DetailTarget | null = activeDetailItem
    ? activeDetailItem.kind === "cpa"
      ? { kind: "cpa", instance: activeDetailItem.instance, account: activeDetailItem.account }
      : activeDetailItem.kind === "direct"
        ? { kind: "direct", entry: activeDetailItem.entry }
        : { kind: "key", entry: activeDetailItem.entry }
    : null;

  function clearFilter() {
    setKeyword("");
    setStatusFilter("all");
    setSource("all");
    clearTarget();
  }

  async function refreshAccounts() {
    const restoreFocus = Boolean(keyword.trim());
    await accountsQuery.refetch();
    if (restoreFocus) requestAnimationFrame(() => searchRef.current?.focus());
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
      const result = await api.useCpaResetCredit({ instance: instance.id, authIndex: String(account.auth_index ?? "") });
      await Promise.all([fetchResetCredits(), reportReset(result)]);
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

  async function toggleProviderKey(entry: ProviderAccountResource) {
    const revision = report?.config_revision;
    const id = freezeLookupKey(entry.provider_id, entry.key_name);
    if (!revision || togglingKey) return;
    const action = entry.enabled ? "停用" : "启用";
    const accepted = await confirm({
      title: `${action}供应商 Key？`,
      confirmLabel: `确认${action}`,
      danger: entry.enabled,
      message: `将${action} ${entry.provider_id} · ${entry.key_name}，影响绑定这把 Key 的 ${entry.models.length} 个模型。此操作不会解除额度冻结。`,
    });
    if (!accepted) return;
    setTogglingKey(id);
    try {
      await api.updateProviderKey(revision, entry.provider_id, entry.key_name, { enabled: !entry.enabled });
      toast.success(`已${action} ${entry.provider_id} · ${entry.key_name}`);
    } catch (error) {
      toast.error(errorText(error));
    } finally {
      await Promise.all([
        queryKeys.cpaAccounts(),
        queryKeys.providers(),
        queryKeys.routes(),
        queryKeys.settings(),
      ].map((queryKey) => client.invalidateQueries({ queryKey })));
      setTogglingKey(null);
    }
  }

  const thresholdTag = formatThresholdTag(
    settings?.quota_freeze_threshold_5h ?? guard?.threshold_5h,
    settings?.quota_freeze_threshold_7d ?? guard?.threshold_7d,
  );

  const pageHead = (
    <PageHeader
      title="账号资源"
      description="跨来源监控 CPA 账号、直接订阅与供应商 Key 的实时额度与冻结状态 · 每 60 秒自动刷新。"
      actions={
        <>
          <Button
            size="sm"
            variant="secondary"
            leadingIcon={<RefreshCw aria-hidden className="size-3.5" />}
            loading={accountsQuery.isFetching}
            onClick={() => void refreshAccounts()}
          >
            刷新
          </Button>
          <Button
            size="sm"
            variant="secondary"
            leadingIcon={<SlidersHorizontal aria-hidden className="size-3.5" />}
            onClick={() => setConfigOpen(true)}
          >
            默认冻结规则{thresholdTag}
          </Button>
          {hasResetEligible && !resetHidden ? (
            <DropdownMenu
              align="end"
              trigger={
                <IconButton aria-label="更多操作" size="sm" variant="secondary">
                  <MoreHorizontal aria-hidden className="size-4" />
                </IconButton>
              }
            >
              <DropdownMenuItem
                icon={<Sparkles aria-hidden className="size-3.5" />}
                disabled={resetLoading}
                onSelect={() => void loadResetCredits()}
              >
                {resetData ? "重新查询全部重置卡" : "按需查询重置卡"}
              </DropdownMenuItem>
            </DropdownMenu>
          ) : null}
        </>
      }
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

  const failedInstances = instances.filter((i) =>
    i.ok === false && (instanceID ? instanceID === i.id : source === "all" || source === "cpa"),
  );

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
          value={`${usableCount} / ${allItems.length}`}
          hint={`${instances.length} 个实例 · ${subscriptions.length} 条订阅 · ${keys.length} 把普通 Key${readableInstances.length < instances.length ? ` · ${instances.length - readableInstances.length} 个实例读取失败` : ""}`}
          tone={readableInstances.length < instances.length ? "critical" : "neutral"}
        />
        <MetricCell
          className="stat"
          label="额度告警"
          value={formatCount(alertCount)}
          hint={alertCount ? (
            <span className="inline-flex flex-wrap items-center gap-x-1.5 gap-y-0.5">
              <span className="whitespace-nowrap">其中 {drainedCount} 个已用尽</span>
              <button
                type="button"
                onClick={() => setStatusFilter("attention")}
                className="whitespace-nowrap text-accent hover:underline"
              >
                仅看需处理
              </button>
            </span>
          ) : "无剩余 ≤ 20% 的已知窗口"}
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

      <FreezeStrip
        freezes={freezes}
        now={now}
        releasingKey={releasing}
        onRelease={(freeze) => void releaseFreeze(freeze)}
      />

      {/* 单行筛选控制条 */}
      <div className="flex flex-wrap items-center gap-2 rounded-panel border border-rule bg-panel px-3.5 py-2.5 shadow-[var(--shadow-deck)]">
        <Input
          ref={searchRef}
          type="search"
          size="sm"
          className="w-[220px]"
          placeholder="搜索账号、邮箱、供应商、Key 或模型…"
          aria-label="搜索账号、邮箱、供应商或项目"
          value={keyword}
          onChange={(event) => setKeyword(event.target.value)}
        />

        <Segmented
          aria-label="筛选资源来源"
          className="max-w-full overflow-x-auto [&_button]:whitespace-nowrap"
          value={instanceID ? "cpa" : source}
          onValueChange={(value) => {
            setSource(value as SourceFilter);
            clearTarget();
          }}
          options={[
            { value: "all", label: `全部 (${allItems.length})` },
            { value: "cpa", label: `CPA (${cpaCount})` },
            { value: "direct", label: `直接订阅 (${directCount})` },
            { value: "key", label: `普通 Key (${keyCount})` },
          ]}
        />

        <Segmented
          aria-label="筛选账号状态"
          className="max-w-full overflow-x-auto [&_button]:whitespace-nowrap"
          value={statusFilter}
          onValueChange={(value) => setStatusFilter(value as StatusFilter)}
          options={[
            { value: "all", label: `全部 (${allItems.length})` },
            { value: "usable", label: `可用 (${usableCount})` },
            { value: "attention", label: `需处理 (${attentionCount})` },
          ]}
        />

        {instanceID ? (
          <button
            type="button"
            onClick={clearFilter}
            className="inline-flex h-7 items-center gap-1 rounded-pill border border-accent-ring bg-accent-soft px-2.5 text-meta font-medium text-accent hover:opacity-85"
          >
            <span>实例：{instanceID}{accountID != null ? ` · 账号 ${accountID}` : ""}</span>
            <X aria-hidden className="size-3.5" />
          </button>
        ) : null}

        <div className="ml-auto flex flex-wrap items-center gap-2">
          <Select
            aria-label="排序方式"
            className="h-7 w-[140px]"
            value={sortMode}
            onChange={(event) => setSortMode(event.target.value as SortMode)}
            options={[
              { value: "urgency", label: "紧急度优先" },
              { value: "lowest", label: "最低剩余升序" },
              { value: "name", label: "按名称排序" },
            ]}
          />
          <Segmented
            aria-label="切换展示视图"
            value={viewMode}
            onValueChange={changeView}
            options={[
              { value: "table", label: <span className="inline-flex items-center gap-1"><List aria-hidden className="size-3.5" />列表</span> },
              { value: "cards", label: <span className="inline-flex items-center gap-1"><LayoutGrid aria-hidden className="size-3.5" />卡片</span> },
            ]}
          />
          <span className="font-mono text-[11px] text-ink-3">显示 {shown.length} / {allItems.length} 个账号</span>
        </div>
      </div>

      {failedInstances.map((instance) => (
        <Banner
          key={instance.id}
          tone="warn"
          title={instance.label || instance.id}
          action={<Button size="sm" variant="secondary" onClick={() => navigate("subscriptions", { instance: instance.id })}>查看实例</Button>}
        >
          {instance.error || "暂时无法读取该实例的账号"}
        </Banner>
      ))}

      {!shown.length ? (
        <Panel>
          <Empty
            title={allItems.length ? "没有找到匹配的账号。" : "还没有账号资源"}
            description={allItems.length ? "请调整搜索词、来源或状态。" : "在订阅管理接入 CPA，或在供应商中添加直接订阅和普通 API Key。"}
            action={allItems.length
              ? <Button variant="secondary" onClick={clearFilter}>重置筛选</Button>
              : <Button onClick={() => navigate("subscriptions")}>前往订阅管理</Button>}
          />
        </Panel>
      ) : viewMode === "table" ? (
        <AccountTable
          items={shown}
          now={now}
          settings={settings}
          policies={policies}
          prices={prices.data}
          configRevision={report?.config_revision}
          releasingKey={releasing}
          accountAction={accountAction}
          togglingKey={togglingKey}
          resetInfoOf={(instance, account) => resetInfoFor(resetData, instance, account)}
          onSelect={(item) => setDetailKey(item.id)}
          onReleaseFreeze={(freeze) => void releaseFreeze(freeze)}
          onConfigurePolicy={(scope, target, title) => setPolicyTarget({ scope, target, title })}
          onEditAccountConfig={(instance, account) => setAccountConfigTarget({ instance, account })}
          onChangeAccountStatus={(instance, account) => void changeAccountStatus(instance, account)}
          onResetAccountRouting={(instance, account) => void resetAccountRouting(instance, account)}
          onToggleProviderKey={(entry) => void toggleProviderKey(entry)}
        />
      ) : (
        <AccountCardGrid
          items={shown}
          now={now}
          settings={settings}
          policies={policies}
          prices={prices.data}
          configRevision={report?.config_revision}
          releasingKey={releasing}
          accountAction={accountAction}
          togglingKey={togglingKey}
          resetInfoOf={(instance, account) => resetInfoFor(resetData, instance, account)}
          onSelect={(item) => setDetailKey(item.id)}
          onReleaseFreeze={(freeze) => void releaseFreeze(freeze)}
          onConfigurePolicy={(scope, target, title) => setPolicyTarget({ scope, target, title })}
          onEditAccountConfig={(instance, account) => setAccountConfigTarget({ instance, account })}
          onChangeAccountStatus={(instance, account) => void changeAccountStatus(instance, account)}
          onResetAccountRouting={(instance, account) => void resetAccountRouting(instance, account)}
          onToggleProviderKey={(entry) => void toggleProviderKey(entry)}
        />
      )}

      <AccountDetailSheet
        target={detailTarget}
        open={Boolean(detailTarget)}
        onOpenChange={(open) => { if (!open) setDetailKey(null); }}
        now={now}
        settings={settings}
        policies={policies}
        policyAvailable={policyAvailable}
        from="accounts"
        configRevision={report?.config_revision}
        releasingKey={releasing}
        onReleaseFreeze={(freeze) => void releaseFreeze(freeze)}
        onConfigurePolicy={(scope, target, title) => setPolicyTarget({ scope, target, title })}
        accountAction={accountAction}
        onChangeAccountStatus={(instance, account) => void changeAccountStatus(instance, account)}
        onResetAccountRouting={(instance, account) => void resetAccountRouting(instance, account)}
        resetInfo={detailTarget?.kind === "cpa" ? resetInfoFor(resetData, detailTarget.instance, detailTarget.account) : null}
        resetHidden={resetHidden}
        resetLoading={resetLoading}
        onLoadResetCredits={() => void loadResetCredits()}
        onRecheckQuota={recheckQuota}
        onUseResetCredit={(instance, account) => void useResetCredit(instance, account)}
        onToggleProviderKey={(entry) => void toggleProviderKey(entry)}
        togglingProviderKey={detailTarget?.kind === "key" && togglingKey === freezeLookupKey(detailTarget.entry.provider_id, detailTarget.entry.key_name)}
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
          onOpenChange={(open) => { if (!open) setPolicyTarget(null); }}
          scope={policyTarget.scope}
          target={policyTarget.target}
          title={policyTarget.title}
          onSaved={() => setPolicyTarget(null)}
        />
      ) : null}
    </div>
  );
}
