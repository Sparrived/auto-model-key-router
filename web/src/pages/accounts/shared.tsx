import { useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api";
import { errorText, formatCount, formatDateTime } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import {
  freezeLookupKey,
  indexQuotaFreezes,
  invalidateFreezeViews,
  useDeadlineRefresh,
  useNow,
} from "@/lib/quota-freeze";
import type {
  CPAAccount,
  CPAAccountInstance,
  CPAAccountsResponse,
  CPAQuotaRecheck,
  CPAQuotaWindow,
  CPAResetCreditUseResponse,
  CPASubscription,
  ProviderAccountResource,
  QuotaFreeze,
  QuotaFreezePolicy,
  SettingsData,
} from "@/lib/types";
import { Badge } from "@/components/ui/Badge";

const AUTO_REFRESH_MS = 60_000;
const FOCUS_REFRESH_STALE_MS = 30_000;

export function findAccountPolicy(
  policies: QuotaFreezePolicy[] | undefined,
  scope: QuotaFreezePolicy["scope"],
  target: string,
): QuotaFreezePolicy | undefined {
  return (policies ?? []).find((policy) => policy.scope === scope && policy.target === target);
}

export function PolicyBadge({ policy, available }: { policy?: QuotaFreezePolicy; available: boolean }) {
  if (!available) return null;
  if (!policy) return <Badge tone="neutral">继承全局</Badge>;
  if (policy.enabled === false) return <Badge tone="warn">已关闭自动冻结</Badge>;
  return <Badge tone="accent">自定义</Badge>;
}

export function clampPercent(value: unknown): number {
  const number = Number(value);
  if (!Number.isFinite(number)) return 0;
  return Math.max(0, Math.min(1, number));
}

export function quotaTone(remaining: number): "critical" | "warn" | "good" {
  if (remaining <= 0.05) return "critical";
  if (remaining <= 0.2) return "warn";
  return "good";
}

export function displayWindows(account: { windows?: CPAQuotaWindow[]; display_windows?: CPAQuotaWindow[] }) {
  return account.display_windows ?? account.windows ?? [];
}

export function isImageWindow(w: CPAQuotaWindow) {
  return w.resource === "image" || !!w.image_quota;
}

// 历史图片快照可在明细中查阅，但过期后不能再作为当前最低额度或告警依据。
export function currentWindows(account: { windows?: CPAQuotaWindow[]; display_windows?: CPAQuotaWindow[] }) {
  const now = Date.now();
  return displayWindows(account).filter((w) => !isImageWindow(w) || (w.forecast?.status !== "stale"
    && !!w.observed_at && Date.parse(w.observed_at) + 600_000 > now && (!w.reset_at || Date.parse(w.reset_at) > now)));
}

// primary / secondary 只是位置，不代表时长。仅使用明确的时间单位或归一化标签。
export function windowDurationKind(w: CPAQuotaWindow): "5h" | "7d" | undefined {
  if (w.window_minutes != null) return w.window_minutes === 300 ? "5h" : w.window_minutes === 10080 ? "7d" : undefined;
  for (const field of [w.window, w.label]) {
    const name = field?.toLowerCase().replace(/[\s_-]/g, "");
    if (name && ["5h", "5小时", "5hour", "fivehour"].includes(name)) return "5h";
    if (name && ["7d", "7天", "weekly", "week", "7day", "sevenday"].includes(name)) return "7d";
  }
  return undefined;
}

export function windowShortLabel(w: CPAQuotaWindow): string {
  const kind = windowDurationKind(w);
  if (kind) return kind;
  if (w.window_minutes === 1440) return "24h";
  if (w.window_minutes === 43200) return "30d";
  const raw = (w.label || w.window || "额度").trim();
  const normalized = raw.toLowerCase().replace(/[\s_-]/g, "");
  if (["24h", "24小时", "daily", "day", "1d"].includes(normalized)) return "24h";
  if (["30d", "30天", "monthly", "month"].includes(normalized)) return "30d";
  return raw;
}

export function compactCountdown(window: CPAQuotaWindow, offsetMs: number, now: number): string {
  if (!window.reset_at) return "";
  const at = Date.parse(window.reset_at);
  if (!Number.isFinite(at)) return "";
  const remaining = at - (Number(offsetMs) || 0) - now;
  if (remaining <= 0) return "即将重置";
  const minutes = Math.round(remaining / 60000);
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return minutes % 60 ? `${hours}h${minutes % 60}m` : `${hours}h`;
  return hours % 24 ? `${Math.floor(hours / 24)}d${hours % 24}h` : `${Math.floor(hours / 24)}d`;
}

export function verboseCountdown(window: CPAQuotaWindow, offsetMs: number, now: number): string {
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

export function formatMetricValue(metric: { value?: number | string; unit?: string; currency?: string }): string {
  const value = Number(metric.value);
  const text = Number.isFinite(value) ? String(Math.round(value * 100) / 100) : String(metric.value ?? "—");
  return [text, metric.unit || metric.currency].filter(Boolean).join(" ");
}

export function quotaHint(account: CPAAccount): string {
  if (!account.quota_error) {
    return account.supports_quota ? "对端没有可读的额度" : "上游未提供额度信号";
  }
  if (account.quota_error.includes("501")) return "对端未配置额度提供者（未装额度插件或 quota_probe）";
  return account.quota_error;
}

export function effectiveThresholds(
  settings: SettingsData | undefined,
  policies: QuotaFreezePolicy[] | undefined,
  scope: QuotaFreezePolicy["scope"],
  target: string,
): { enabled: boolean; fiveHour: number; sevenDay: number } {
  const policy = target ? findAccountPolicy(policies, scope, target) : undefined;
  const global5h = Number(settings?.quota_freeze_threshold_5h) || 0;
  const global7d = Number(settings?.quota_freeze_threshold_7d) || 0;
  if (policy?.enabled === false) {
    return { enabled: false, fiveHour: 0, sevenDay: 0 };
  }
  return {
    enabled: true,
    fiveHour: policy?.threshold_5h != null ? policy.threshold_5h : global5h,
    sevenDay: policy?.threshold_7d != null ? policy.threshold_7d : global7d,
  };
}

export function thresholdForWindow(
  window: CPAQuotaWindow,
  thresholds?: { enabled: boolean; fiveHour: number; sevenDay: number },
): number | undefined {
  if (!thresholds?.enabled || isImageWindow(window)) return undefined;
  const kind = windowDurationKind(window);
  if (kind === "5h" && thresholds.fiveHour > 0) return thresholds.fiveHour;
  if (kind === "7d" && thresholds.sevenDay > 0) return thresholds.sevenDay;
  return undefined;
}

// 一次请求可能生成多张图片；缺少张数不能当作生成 0 张或 1 张。
export function imageCounts(requests: number, images?: number, unknown = 0) {
  const known = images == null ? "张数未知" : `已知 ${formatCount(images)} 张`;
  const missing = unknown > 0 && images != null ? ` · ${formatCount(unknown)} 次张数未知` : "";
  return `${formatCount(requests)} 次生图请求 · ${known}${missing}`;
}

export function lowestRemaining(account: { windows?: CPAQuotaWindow[]; display_windows?: CPAQuotaWindow[] }): number | null {
  const values = currentWindows(account).map((window) => clampPercent(window.remaining));
  return values.length ? Math.min(...values) : null;
}

export function canUse(account: CPAAccount): boolean {
  // 一个独立资源池见底不代表其他池也不可用。账号可用性仍看原始状态。
  return !account.disabled && !account.unavailable && !account.quota_exhausted && lowestRemaining({ windows: account.windows }) !== 0;
}

// 低额度账号在耗尽之前仍可用，两个筛选允许重叠。
export function needsAttention(account: CPAAccount): boolean {
  const lowest = lowestRemaining(account);
  return Boolean(account.disabled || account.unavailable || account.quota_exhausted || account.quota_below_floor || account.quota_error)
    || (lowest !== null && lowest <= 0.2);
}

export function statusBadge(account: CPAAccount): { text: string; tone: "good" | "warn" | "neutral" | "critical" } {
  if (account.disabled) return { text: "已停用", tone: "neutral" };
  if (account.unavailable) return { text: "冷却中", tone: "warn" };
  if (!canUse(account)) return { text: "不可用", tone: "critical" };
  if (account.status && account.status !== "active") return { text: account.status, tone: "neutral" };
  return { text: "可用", tone: "good" };
}

export function directSubscriptionOK(entry: CPASubscription): boolean {
  return entry.ok !== false && !entry.error && !entry.freeze && lowestRemaining(entry) !== 0;
}

export type AccountResourceItem =
  | {
      id: string;
      kind: "cpa";
      instance: CPAAccountInstance;
      account: CPAAccount;
      title: string;
      available: boolean;
      attention: boolean;
      lowest: number | null;
      frozen: boolean;
      disabled: boolean;
      urgency: number;
      searchText: string;
    }
  | {
      id: string;
      kind: "direct";
      entry: CPASubscription;
      title: string;
      available: boolean;
      attention: boolean;
      lowest: number | null;
      frozen: boolean;
      disabled: boolean;
      urgency: number;
      searchText: string;
    }
  | {
      id: string;
      kind: "key";
      entry: ProviderAccountResource;
      title: string;
      available: boolean;
      attention: boolean;
      lowest: number | null;
      frozen: boolean;
      disabled: boolean;
      urgency: number;
      searchText: string;
    };

export function compareResourceUrgency(a: AccountResourceItem, b: AccountResourceItem): number {
  if (a.urgency !== b.urgency) return a.urgency - b.urgency;
  const aLow = a.lowest ?? 2;
  const bLow = b.lowest ?? 2;
  if (aLow !== bLow) return aLow - bLow;
  return a.title.localeCompare(b.title, "zh-CN", { numeric: true, sensitivity: "base" });
}

function showQuotaRecheck(result?: CPAQuotaRecheck, prefix = "") {
  const retry = result?.retrying ? "后台将继续复查。" : "";
  if (result?.quota === "disabled") return toast(`${prefix}账号已停用或自动冻结已关闭，未处理冷却。`);
  if (result?.quota === "limited") return toast(`${prefix}额度仍受限，未解除冷却。${retry}`);
  if (result?.quota !== "available") return toast(`${prefix}尚未确认额度恢复。${retry}`);

  const message = `${prefix}额度可用${result.released ? `，已解除 ${result.released} 条 AMKR 冻结` : ""}`;
  switch (result.routing) {
    case "cleared": return toast.success(`${message}，已清除 CPA 额度冷却。`);
    case "none": return toast.success(`${message}，CPA 无冷却。`);
    case "manual": return toast(`${message}。CPA 冷却已保留，请核对原因后手动处理。`);
    case "failed": return toast.warning(`${message}，但未确认 CPA 冷却已清除。${retry}`);
    default: return toast(`${message}，CPA 冷却状态未知。${retry}`);
  }
}

export function useAccountReport() {
  const accountsQuery = useQuery({
    queryKey: queryKeys.cpaAccounts(),
    queryFn: api.cpaAccounts,
    // 自动刷新只替换查询数据；后台标签页暂停，切回前台时补刷一次。
    // 每次刷新都是对 CPA 与上游的一次真实扇出：读数 30 秒内视为新鲜，来回切标签页
    // 不会连发请求。staleTime 只拦切回前台这一路，周期刷新、手动刷新与冻结到期不受影响。
    retry: false,
    staleTime: FOCUS_REFRESH_STALE_MS,
    refetchInterval: AUTO_REFRESH_MS,
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: true,
  });
  const settingsQuery = useQuery({
    queryKey: queryKeys.settings(),
    queryFn: api.settings,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const client = useQueryClient();
  // 倒计时只重算本地时间；60 秒周期刷新之外，到最近一条 expires_at 还会额外 refetch 一次。
  const now = useNow();
  // 正在解冻的 Key（freezeLookupKey 结果）；同一时刻只放行一次解冻请求。
  const [releasing, setReleasing] = useState<string | null>(null);
  const [accountAction, setAccountAction] = useState("");
  const report = accountsQuery.data as CPAAccountsResponse | undefined;
  const settings = settingsQuery.data?.settings;
  const policies = settings?.quota_freeze_policies;
  const policyAvailable = Boolean(settings);

  // 冻结列表随账号资源响应一起回来（顶层 freezes），不再单独请求一次；逐 Key 的徽标/明细
  // 按 provider_id + key_name 索引出来。顶层数组缺省（后端过渡版本）时退回逐条字段汇总，
  // 不让「有冻结徽标但计数为 0」这种自相矛盾的画面出现。
  const freezes = useMemo(() => {
    if (report?.freezes) return report.freezes;
    const fallback = new Map<string, QuotaFreeze>();
    for (const entry of [...report?.subscriptions ?? [], ...report?.provider_keys ?? []]) {
      if (entry.freeze) fallback.set(freezeLookupKey(entry.freeze.provider_id, entry.freeze.key_name), entry.freeze);
    }
    for (const instance of report?.instances ?? []) {
      for (const item of instance.frozen_keys ?? []) {
        fallback.set(freezeLookupKey(item.provider_id, item.key_name), {
          provider_id: item.provider_id,
          key_name: item.key_name,
        });
      }
    }
    return [...fallback.values()];
  }, [report]);
  const freezeIndex = useMemo(() => indexQuotaFreezes(freezes), [freezes]);
  // 顶层 freezes 已包含全部冻结；订阅条目里的 freeze 再合并一次，兼容顶层数组暂缺的
  // 过渡版本。expires_at 是冻结到期额外补刷的时间，不能用 reset_at 代替。
  const freezeDeadlines = useMemo(() => {
    const list = [
      ...(report?.freezes ?? []),
      ...[...report?.subscriptions ?? [], ...report?.provider_keys ?? []].flatMap((entry) => entry.freeze ? [entry.freeze] : []),
    ];
    return list.map((freeze) => freeze.expires_at);
  }, [report]);
  useDeadlineRefresh(freezeDeadlines, () => {
    // 到点徽标必须自己消失：周期刷新之外，expires_at 到点再补一次 refetch。
    void accountsQuery.refetch();
  });
  // 手工解冻：DELETE 只解除本次冻结并附抑制窗口，不写配置；成功后账号资源与
  // 冻结列表两个查询一起失效（供应商页共用同一份冻结列表缓存）。
  async function releaseFreeze(freeze: Pick<QuotaFreeze, "provider_id" | "key_name">) {
    const id = freezeLookupKey(freeze.provider_id, freeze.key_name);
    if (releasing) return;
    setReleasing(id);
    try {
      const result = await api.releaseQuotaFreeze(freeze.provider_id, freeze.key_name);
      const suppressed = result.suppressed_until ? `，抑制至 ${formatDateTime(result.suppressed_until)}` : "";
      toast.success(`已解除 ${freeze.provider_id} · ${freeze.key_name} 的额度冻结${suppressed}。`);
      await invalidateFreezeViews(client);
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        // 冻结已被别的路径解除（到期自动解冻/别处手工解冻）：刷新一下追上真实状态。
        toast("该 Key 当前没有冻结，已刷新列表。");
        await invalidateFreezeViews(client);
      } else {
        toast.error(`解除额度冻结失败：${errorText(error)}`);
      }
    } finally {
      setReleasing(null);
    }
  }
  async function recheckQuota(instance: CPAAccountInstance, account: CPAAccount) {
    const authIndex = String(account.auth_index ?? "");
    if (!authIndex || accountAction || account.disabled) return;
    setAccountAction(`${instance.id}:${authIndex}:recheck`);
    try {
      const result = await api.recheckCPAQuota(instance.id, authIndex);
      showQuotaRecheck(result);
      await invalidateFreezeViews(client);
    } catch (error) {
      toast.error(`重新检测失败：${errorText(error)}`);
    } finally {
      setAccountAction("");
    }
  }

  function reportReset(result: CPAResetCreditUseResponse) {
    // HTTP 200 也可能是未消费或已经兑过，不能引导用户重复用卡。
    switch (result.outcome) {
      case "reset": showQuotaRecheck(result.recheck, "重置卡已使用。"); break;
      case "no_credit": toast("没有可用的重置卡。"); break;
      case "nothing_to_reset": toast("当前额度无需重置。"); break;
      case "already_redeemed": toast("这张重置卡已兑换过。"); break;
      default: toast.warning("未确认重置结果，请先核对额度和剩余卡数。");
    }
    return invalidateFreezeViews(client);
  }
  return { accountsQuery, report, settings, policies, policyAvailable, freezes, freezeIndex, now, releasing, releaseFreeze,
    accountAction, setAccountAction, recheckQuota, reportReset };
}
