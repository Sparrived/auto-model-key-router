// 订阅管理 · 直接订阅详情（OpenCode Go / Command Code 等自动发现订阅）
// 让「订阅管理」真正涵盖全部订阅来源：直观查看窗口、解冻、调整冻结策略并一键跳往供应商管理 Key。

import { ExternalLink, ShieldCheck } from "lucide-react";
import { navigate } from "@/app/router";
import { ProviderIcon } from "@/lib/brand-icons";
import { freezeLookupKey, freezeReasonText, freezeResetCountdown } from "@/lib/quota-freeze";
import type { CPASubscription, QuotaFreeze, QuotaFreezePolicy, SettingsData } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { Panel } from "@/components/ui/Panel";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/Tabs";
import { useUsagePrices } from "../accounts/quota-forecast";
import { QuotaWindowDetailCard } from "../accounts/quota-forecast-detail";
import { effectiveThresholds, formatMetricValue, PolicyBadge, thresholdForWindow } from "../accounts/shared";

function pctLabel(value: number | null | undefined): string {
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0) return "关闭";
  return `${Math.round(n * 1000) / 10}%`;
}

export interface DirectSubDetailProps {
  entry: CPASubscription;
  now: number;
  settings?: SettingsData;
  policy?: QuotaFreezePolicy;
  policyAvailable: boolean;
  releasingKey: string | null;
  onReleaseFreeze: (freeze: Pick<QuotaFreeze, "provider_id" | "key_name">) => void;
  onOpenPolicy: () => void;
}

export function DirectSubDetail({
  entry,
  now,
  settings,
  policy,
  policyAvailable,
  releasingKey,
  onReleaseFreeze,
  onOpenPolicy,
}: DirectSubDetailProps) {
  const target = entry.provider_id && entry.key_name ? `${entry.provider_id}/${entry.key_name}` : "";
  const windows = entry.windows ?? [];
  const needPrices = windows.some((w) => w.forecast?.capacity?.status === "estimated");
  const prices = useUsagePrices(needPrices);
  const thresholds = effectiveThresholds(settings, policy ? [policy] : [], "subscription", target);
  const freeze = entry.freeze;
  const freezeId = freeze ? freezeLookupKey(freeze.provider_id, freeze.key_name) : "";
  const signals = Object.entries(entry.signals ?? {}).sort(([a], [b]) => a.localeCompare(b));

  const global5h = settings?.quota_freeze_threshold_5h ?? 0;
  const global7d = settings?.quota_freeze_threshold_7d ?? 0;
  const globalWhite = settings?.quota_freeze_threshold_whitelist ?? [];
  const freezeDisabled = policy?.enabled === false;

  return (
    <div className="space-y-4">
      {/* 顶部身份头 */}
      <div className="flex flex-wrap items-start justify-between gap-3 rounded-panel border border-rule bg-panel px-4 py-3.5 shadow-[var(--shadow-deck)]">
        <div className="flex min-w-0 items-start gap-3">
          <div className="flex size-9 shrink-0 items-center justify-center rounded-control border border-rule bg-sunken text-ink">
            <ProviderIcon id={entry.provider_id || entry.vendor} baseUrl={entry.base_url} size={20} />
          </div>
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="truncate text-title font-semibold text-ink">
                {entry.vendor || entry.kind || entry.id || "直接订阅"}
              </h2>
              <Badge tone="neutral">直接订阅 · 自动发现</Badge>
              {entry.plan ? <Badge tone="neutral">{entry.plan}</Badge> : null}
              {entry.tier_id ? <Badge tone="neutral">{entry.tier_id}</Badge> : null}
            </div>
            <div className="mt-1 flex flex-wrap items-center gap-x-2 text-meta text-ink-3">
              <span className="font-mono text-ink-2">
                {entry.key_name ? `${entry.provider_id} · ${entry.key_name}` : entry.provider_id}
              </span>
              {entry.account ? <span>· 账号 {entry.account}</span> : null}
              <span>· 来源于供应商配置（只读自动识别）</span>
            </div>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {entry.provider_id ? (
            <Button
              size="sm"
              variant="secondary"
              trailingIcon={<ExternalLink aria-hidden className="size-3.5" />}
              onClick={() => navigate("providers", { id: entry.provider_id })}
            >
              在供应商页管理 Key
            </Button>
          ) : null}
        </div>
      </div>

      {freeze ? (
        <Banner
          tone={freeze.trigger === "threshold" ? "warn" : "critical"}
          title={freeze.trigger === "threshold" ? "此订阅 Key 已被提前冻结" : "此订阅 Key 已被自动冻结"}
          action={
            <Button size="sm" variant="secondary" loading={releasingKey === freezeId} onClick={() => onReleaseFreeze(freeze)}>
              解除冻结
            </Button>
          }
        >
          <div>{freezeReasonText(freeze)}</div>
          {freezeResetCountdown(freeze, now) ? (
            <div className="mt-0.5 font-mono text-[11px]">{freezeResetCountdown(freeze, now)}</div>
          ) : null}
        </Banner>
      ) : null}

      <Tabs defaultValue="quota">
        <TabsList aria-label="直接订阅分区" className="max-w-full overflow-x-auto">
          <TabsTrigger value="quota" className="shrink-0 whitespace-nowrap">额度与信号</TabsTrigger>
          <TabsTrigger value="policy" className="shrink-0 whitespace-nowrap">冻结策略</TabsTrigger>
        </TabsList>

        <TabsContent value="quota" className="space-y-3">
          {entry.ok === false || entry.error ? (
            <Banner tone="critical">{entry.error || "读取订阅额度失败"}</Banner>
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
            <Panel title="补充指标">
              <div className="flex flex-wrap gap-2">
                {(entry.summary ?? []).map((metric, index) => (
                  <Badge key={`${metric.key ?? index}`} tone="neutral">
                    {metric.label || metric.key} {formatMetricValue(metric)}
                  </Badge>
                ))}
              </div>
            </Panel>
          ) : null}

          {signals.length ? (
            <details className="rounded-panel border border-rule bg-panel px-4 py-3 text-meta">
              <summary className="cursor-pointer font-medium text-ink-2">原始信号（{signals.length} 项）</summary>
              <dl className="mt-2.5 grid grid-cols-[minmax(0,1fr)_minmax(0,1.5fr)] gap-x-3 gap-y-1 border-t border-rule pt-2 font-mono text-[11px]">
                {signals.map(([k, v]) => (
                  <div key={k} className="contents">
                    <dt className="truncate text-ink-3" title={k}>{k}</dt>
                    <dd className="break-all text-ink-2">{String(v)}</dd>
                  </div>
                ))}
              </dl>
            </details>
          ) : null}
        </TabsContent>

        <TabsContent value="policy">
          <Panel
            title="订阅冻结策略"
            description="单条直接订阅的任一窗口硬性耗尽或触及提前底限时，自动冻结对应的供应商 Key。"
            actions={
              target ? (
                <Button size="sm" variant="secondary" leadingIcon={<ShieldCheck aria-hidden className="size-3.5" />} onClick={onOpenPolicy}>
                  编辑冻结规则
                </Button>
              ) : null
            }
          >
            <div className="grid gap-3 sm:grid-cols-4">
              <div className="rounded-control bg-sunken/55 p-2.5">
                <div className="text-[11px] text-ink-3">策略模式</div>
                <div className="mt-1"><PolicyBadge policy={policy} available={policyAvailable} /></div>
              </div>
              <div className="rounded-control bg-sunken/55 p-2.5">
                <div className="text-[11px] text-ink-3">5h 提前底限</div>
                <div className="mt-1 font-mono text-dense font-semibold text-ink">
                  {freezeDisabled ? "已关闭" : policy?.threshold_5h != null ? pctLabel(policy.threshold_5h) : `继承 (${pctLabel(global5h)})`}
                </div>
              </div>
              <div className="rounded-control bg-sunken/55 p-2.5">
                <div className="text-[11px] text-ink-3">7d 提前底限</div>
                <div className="mt-1 font-mono text-dense font-semibold text-ink">
                  {freezeDisabled ? "已关闭" : policy?.threshold_7d != null ? pctLabel(policy.threshold_7d) : `继承 (${pctLabel(global7d)})`}
                </div>
              </div>
              <div className="rounded-control bg-sunken/55 p-2.5">
                <div className="text-[11px] text-ink-3">提前冻结白名单</div>
                <div className="mt-1 text-dense font-semibold text-ink">
                  {freezeDisabled ? "—" : policy?.whitelist != null ? `${policy.whitelist.length} 个（自定义）` : `${globalWhite.length} 个（继承全局）`}
                </div>
              </div>
            </div>
          </Panel>
        </TabsContent>
      </Tabs>
    </div>
  );
}
