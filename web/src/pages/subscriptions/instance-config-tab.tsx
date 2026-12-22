// 订阅管理 · Tab 4：配置与策略
// 将分散在「管理实例」「实例操作 → 实例配置」「实例操作 → 冻结规则」三处的实例级配置统一收口。
// 安全红线：仅当用户点击「编辑连接与采集」或「移除实例」时才按需请求 /api/cpa-instances，
// 外部管理密钥只在局部 state 存活，关闭即销毁，绝不进入查询缓存或轮询链路。

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { ExternalLink, Pencil, Settings2, ShieldCheck, Trash2 } from "lucide-react";
import { toast } from "sonner";
import { navigate } from "@/app/router";
import { api, ApiError } from "@/lib/api";
import { ProviderIcon } from "@/lib/brand-icons";
import { errorText, formatDateTime } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAAccountInstance, QuotaFreezePolicy, SettingsData } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { CopyChip } from "@/components/ui/CopyChip";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Panel } from "@/components/ui/Panel";
import { Switch } from "@/components/ui/Switch";
import {
  type InstanceRecord,
  normalizeInstanceRecords,
  toInstanceMap,
} from "./add-instance-sheet";
import { PolicyBadge } from "../accounts/shared";
import { USAGE_COLLECTION_LABELS } from "../accounts/usage-panel";

function pctLabel(value: number | null | undefined): string {
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0) return "关闭";
  return `${Math.round(n * 1000) / 10}%`;
}

export interface InstanceConfigTabProps {
  instance: CPAAccountInstance;
  settings?: SettingsData;
  policy?: QuotaFreezePolicy;
  policyAvailable: boolean;
  onOpenPolicy: () => void;
  onOpenRuntimeConfig: () => void;
  onRemoved: () => void;
}

export function InstanceConfigTab({
  instance,
  settings,
  policy,
  policyAvailable,
  onOpenPolicy,
  onOpenRuntimeConfig,
  onRemoved,
}: InstanceConfigTabProps) {
  const client = useQueryClient();
  const confirm = useConfirm();

  const [editing, setEditing] = useState(false);
  const [loadingConn, setLoadingConn] = useState(false);
  const [savingConn, setSavingConn] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [connError, setConnError] = useState("");
  const [revision, setRevision] = useState("");
  const [allRecords, setAllRecords] = useState<InstanceRecord[]>([]);
  const [initialRecord, setInitialRecord] = useState<InstanceRecord | null>(null);
  const [draft, setDraft] = useState<InstanceRecord | null>(null);

  const isWorker = Boolean(instance.worker);
  const linked = instance.linked_providers ?? [];
  const offset = (instance.accounts ?? []).find((a) => a.server_time_offset_ms !== undefined)?.server_time_offset_ms;
  const usageMeta = instance.usage_status ? USAGE_COLLECTION_LABELS[instance.usage_status] : null;

  async function beginEdit() {
    if (loadingConn) return;
    setLoadingConn(true);
    setConnError("");
    try {
      const listed = await api.cpaInstances();
      const records = normalizeInstanceRecords(listed.instances);
      const target = records.find((r) => r.id === instance.id);
      if (!target) {
        setConnError("在配置文件中没有找到该实例，请刷新列表。");
        return;
      }
      setRevision(listed.config_revision ?? "");
      setAllRecords(records);
      setInitialRecord(target);
      setDraft({ ...target });
      setEditing(true);
    } catch (cause) {
      setConnError(errorText(cause));
    } finally {
      setLoadingConn(false);
    }
  }

  function cancelEdit() {
    setEditing(false);
    setDraft(null);
    setInitialRecord(null);
    setAllRecords([]);
    setRevision("");
    setConnError("");
  }

  async function saveConnection() {
    if (!draft || !initialRecord || !revision || savingConn) return;
    const trimmedId = draft.id.trim();
    if (!trimmedId) {
      setConnError("实例 ID 不能为空。");
      return;
    }
    if (trimmedId !== initialRecord.id && allRecords.some((r) => r.id === trimmedId)) {
      setConnError(`实例 ID 重复：${trimmedId}`);
      return;
    }
    const startingExternalQueue = !draft.worker && draft.collect_usage
      && (!initialRecord.collect_usage || initialRecord.base_url !== draft.base_url.trim());
    if (startingExternalQueue) {
      const accepted = await confirm({
        title: "开启逐账号用量采集？",
        message: `实例 ${trimmedId} 的用量事件读取后会从 CPA 队列移除。请确保 AMKR 独占该队列，否则其他统计工具会漏记。`,
        confirmLabel: "开启并保存",
        danger: true,
      });
      if (!accepted) return;
    }

    setSavingConn(true);
    setConnError("");
    try {
      const nextRecords = allRecords.map((row) => row.id === initialRecord.id ? draft : row);
      await api.saveCPAInstances(revision, toInstanceMap(nextRecords));
      toast.success("实例连接与采集配置已保存。");
      cancelEdit();
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() }),
        client.invalidateQueries({ queryKey: queryKeys.settings() }),
      ]);
    } catch (cause) {
      setConnError(cause instanceof ApiError && cause.status === 409
        ? "配置已被其它改动更新，请取消后重新点击编辑再保存。"
        : errorText(cause));
    } finally {
      setSavingConn(false);
    }
  }

  async function removeInstance() {
    if (isWorker || removing) return;
    const accepted = await confirm({
      title: `移除外部 CPA 实例「${instance.label || instance.id}」？`,
      message: "仅从 AMKR 配置中移除此外部实例的连接记录，不会影响远端 CPA 服务本身；关联的账号级冻结策略会被清理。",
      confirmLabel: "确认移除",
      danger: true,
    });
    if (!accepted) return;
    setRemoving(true);
    setConnError("");
    try {
      const listed = await api.cpaInstances();
      const rev = listed.config_revision ?? "";
      if (!rev) throw new Error("未获取到配置版本，无法移除。");
      const records = normalizeInstanceRecords(listed.instances).filter((r) => r.id !== instance.id);
      await api.saveCPAInstances(rev, toInstanceMap(records));
      toast.success(`已移除外部实例 ${instance.id}。`);
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() }),
        client.invalidateQueries({ queryKey: queryKeys.settings() }),
      ]);
      onRemoved();
    } catch (cause) {
      setConnError(cause instanceof ApiError && cause.status === 409
        ? "配置已被其它改动更新，请重试。"
        : errorText(cause));
    } finally {
      setRemoving(false);
    }
  }

  const global5h = settings?.quota_freeze_threshold_5h ?? 0;
  const global7d = settings?.quota_freeze_threshold_7d ?? 0;
  const globalWhite = settings?.quota_freeze_threshold_whitelist ?? [];
  const freezeDisabled = policy?.enabled === false;
  const eff5h = freezeDisabled ? "已关闭" : policy?.threshold_5h != null ? pctLabel(policy.threshold_5h) : `继承 (${pctLabel(global5h)})`;
  const eff7d = freezeDisabled ? "已关闭" : policy?.threshold_7d != null ? pctLabel(policy.threshold_7d) : `继承 (${pctLabel(global7d)})`;
  const effWhite = freezeDisabled ? "—" : policy?.whitelist != null ? `${policy.whitelist.length} 个（自定义）` : `${globalWhite.length} 个（继承全局）`;

  return (
    <div className="space-y-4">
      {/* 分节 1：连接、采集与实例元信息 */}
      <Panel
        title="连接与用量采集"
        description={isWorker
          ? "本机托管实例的端口与密钥由 AMKR 自动管理，此处可修改显示名称与用量采集开关。"
          : "管理 AMKR 连接此外部 CPA 管理面使用的地址、密钥与逐账号用量采集。"}
        actions={
          !editing ? (
            <Button
              size="sm"
              variant="secondary"
              leadingIcon={<Pencil aria-hidden className="size-3.5" />}
              loading={loadingConn}
              onClick={() => void beginEdit()}
            >
              编辑连接与采集
            </Button>
          ) : null
        }
      >
        <div className="space-y-3">
          {connError ? <Banner tone="critical">{connError}</Banner> : null}

          {editing && draft ? (
            <div className="space-y-3 rounded-control border border-rule bg-sunken/40 p-3.5">
              {draft.worker ? (
                <p className="text-[11px] text-ink-3">本机托管 · 实例 ID、地址和管理密钥仅可在本机配置文件中修改。</p>
              ) : null}
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label="实例 ID">
                  <Input
                    disabled={draft.worker || savingConn}
                    value={draft.id}
                    onChange={(e) => setDraft((cur) => cur ? { ...cur, id: e.target.value } : cur)}
                  />
                </Field>
                <Field label="显示名称">
                  <Input
                    disabled={savingConn}
                    value={draft.label}
                    placeholder="留空使用实例 ID"
                    onChange={(e) => setDraft((cur) => cur ? { ...cur, label: e.target.value } : cur)}
                  />
                </Field>
                <Field label="实例地址">
                  <Input
                    disabled={draft.worker || savingConn}
                    value={draft.base_url}
                    onChange={(e) => setDraft((cur) => cur ? { ...cur, base_url: e.target.value } : cur)}
                  />
                </Field>
                {!draft.worker ? (
                  <Field label="管理密钥">
                    <Input
                      type="password"
                      autoComplete="off"
                      disabled={savingConn}
                      value={draft.management_key}
                      onChange={(e) => setDraft((cur) => cur ? { ...cur, management_key: e.target.value } : cur)}
                    />
                  </Field>
                ) : null}
              </div>
              <Switch
                label="逐账号用量采集"
                checked={draft.collect_usage}
                disabled={savingConn}
                description={draft.worker
                  ? "由本机 SDK 直接回传脱敏用量事件，不消费 CPA 队列。"
                  : "读取后从 CPA 队列移除事件，需由当前 AMKR 独占队列。"}
                onCheckedChange={(collect_usage) => setDraft((cur) => cur ? { ...cur, collect_usage } : cur)}
              />
              <div className="flex justify-end gap-2 pt-1">
                <Button size="sm" variant="secondary" disabled={savingConn} onClick={cancelEdit}>取消</Button>
                <Button size="sm" variant="primary" loading={savingConn} onClick={() => void saveConnection()}>保存更改</Button>
              </div>
            </div>
          ) : (
            <dl className="grid gap-3 text-meta sm:grid-cols-2 xl:grid-cols-3">
              <div>
                <dt className="text-[11px] text-ink-3">实例 ID</dt>
                <dd className="mt-0.5 font-mono text-ink">{instance.id}</dd>
              </div>
              <div className="min-w-0">
                <dt className="text-[11px] text-ink-3">实例端点</dt>
                <dd className="mt-0.5"><CopyChip text={instance.base_url || "-"} label="复制 CPA 实例地址" /></dd>
              </div>
              <div>
                <dt className="text-[11px] text-ink-3">逐账号用量采集</dt>
                <dd className="mt-0.5">
                  {usageMeta ? <Badge tone={usageMeta.tone} dot>{usageMeta.text}</Badge> : <span className="text-ink-3">—</span>}
                </dd>
              </div>
              <div>
                <dt className="text-[11px] text-ink-3">关联供应商</dt>
                <dd className="mt-1 flex flex-wrap gap-1.5">
                  {linked.length ? linked.map((pid) => (
                    <button
                      key={pid}
                      type="button"
                      onClick={() => navigate("providers", { id: pid })}
                      className="inline-flex items-center gap-1 rounded-chip border border-rule-strong bg-sunken px-2 py-0.5 font-mono text-[11px] text-ink hover:border-accent hover:text-accent"
                    >
                      <ProviderIcon id={pid} baseUrl={instance.base_url} size={12} />
                      <span>{pid}</span>
                      <ExternalLink aria-hidden className="size-2.5 opacity-70" />
                    </button>
                  )) : <span className="text-ink-3">未关联供应商</span>}
                </dd>
              </div>
              {offset !== undefined ? (
                <div>
                  <dt className="text-[11px] text-ink-3">时钟同步</dt>
                  <dd className="mt-0.5 font-mono text-ink">
                    {offset}ms <span className="font-sans text-ink-3">（{Math.abs(offset) < 2000 ? "同步良好" : "时差较大"}）</span>
                  </dd>
                </div>
              ) : null}
              {instance.observed_at ? (
                <div>
                  <dt className="text-[11px] text-ink-3">最近观测</dt>
                  <dd className="mt-0.5 font-mono text-ink">{formatDateTime(instance.observed_at)}</dd>
                </div>
              ) : null}
            </dl>
          )}
        </div>
      </Panel>

      {/* 分节 2：额度冻结策略 */}
      <Panel
        title="实例冻结策略"
        description="当该实例内全部启用账号均触及耗尽或提前底限时，自动冻结指向该实例的 AMKR 上游 Key。"
        actions={
          <Button size="sm" variant="secondary" leadingIcon={<ShieldCheck aria-hidden className="size-3.5" />} onClick={onOpenPolicy}>
            编辑冻结规则
          </Button>
        }
      >
        <div className="grid gap-3 sm:grid-cols-4">
          <div className="rounded-control bg-sunken/55 p-2.5">
            <div className="text-[11px] text-ink-3">策略模式</div>
            <div className="mt-1"><PolicyBadge policy={policy} available={policyAvailable} /></div>
          </div>
          <div className="rounded-control bg-sunken/55 p-2.5">
            <div className="text-[11px] text-ink-3">5h 提前底限</div>
            <div className="mt-1 font-mono text-dense font-semibold text-ink">{eff5h}</div>
          </div>
          <div className="rounded-control bg-sunken/55 p-2.5">
            <div className="text-[11px] text-ink-3">7d 提前底限</div>
            <div className="mt-1 font-mono text-dense font-semibold text-ink">{eff7d}</div>
          </div>
          <div className="rounded-control bg-sunken/55 p-2.5">
            <div className="text-[11px] text-ink-3">提前冻结白名单</div>
            <div className="mt-1 text-dense font-semibold text-ink">{effWhite}</div>
          </div>
        </div>
      </Panel>

      {/* 分节 3：CPA v8 运行配置 */}
      <Panel
        title="CPA v8 运行配置"
        description="远程修改外部 CPA 实例的调试日志、请求重试次数、账号路由策略与客户端 API Key（ETag 并发安全）。"
        actions={
          !isWorker ? (
            <Button size="sm" variant="secondary" leadingIcon={<Settings2 aria-hidden className="size-3.5" />} onClick={onOpenRuntimeConfig}>
              实例配置
            </Button>
          ) : null
        }
      >
        {isWorker ? (
          <Banner tone="neutral">
            本机托管实例每次启动由 AMKR 自动生成配置，不支持远程修改 CPA v8 运行配置。
          </Banner>
        ) : (
          <p className="text-meta text-ink-2">
            点击右上角「实例配置」按需从对端读取最新配置与 ETag；保存仅写入经过校验的安全字段，不改写 AMKR 连接信息。
          </p>
        )}
      </Panel>

      {/* 分节 4：危险操作区（外部实例移除） */}
      {!isWorker ? (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-panel border border-critical/30 bg-critical-bg/35 px-4 py-3">
          <div>
            <div className="text-dense font-semibold text-critical-ink">移除外部 CPA 实例</div>
            <div className="text-[11px] text-ink-3">从 AMKR 中断开此实例连接并清理对应冻结策略，不影响远端服务数据。</div>
          </div>
          <Button
            size="sm"
            variant="danger-ghost"
            leadingIcon={<Trash2 aria-hidden className="size-3.5" />}
            loading={removing}
            onClick={() => void removeInstance()}
          >
            移除实例
          </Button>
        </div>
      ) : null}
    </div>
  );
}
