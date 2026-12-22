// 统一「添加 CPA 实例」抽屉：用一个入口分流「本机托管实例」与「外部 CPA 实例」，
// 取代旧版页头并列「管理实例」+「新建托管实例」两个语义重叠的按钮。
// 安全红线：仅在打开时按需读取 /api/cpa-instances，草稿与外部管理密钥绝不进入查询缓存。

import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Wrench } from "lucide-react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAInstance } from "@/lib/types";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Segmented } from "@/components/ui/Segmented";
import { Sheet } from "@/components/ui/Sheet";
import { Skeleton } from "@/components/ui/Skeleton";
import { Switch } from "@/components/ui/Switch";

export interface InstanceRecord {
  id: string;
  worker: boolean;
  label: string;
  base_url: string;
  management_key: string;
  collect_usage: boolean;
}

export function normalizeInstanceRecords(value: unknown): InstanceRecord[] {
  if (!value || typeof value !== "object") return [];
  const array = Array.isArray(value);
  return Object.entries(value).map(([id, raw]) => {
    const item = raw as CPAInstance | null;
    return {
      id: array ? String(item?.id ?? "") : id,
      worker: item?.worker === true,
      label: String(item?.label ?? ""),
      base_url: String(item?.base_url ?? ""),
      management_key: item?.worker === true ? "" : String(item?.management_key ?? ""),
      collect_usage: item?.collect_usage === true,
    };
  });
}

export function toInstanceMap(records: InstanceRecord[]): Record<string, CPAInstance> {
  const object: Record<string, CPAInstance> = Object.create(null);
  for (const row of records) {
    const id = row.id.trim();
    object[id] = {
      ...(row.worker ? { worker: true } : { management_key: row.management_key.trim() }),
      label: row.label.trim(),
      base_url: row.base_url.trim(),
      collect_usage: row.collect_usage,
    };
  }
  return object;
}

export interface AddInstanceSheetProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (id: string) => void;
  onOpenComponent?: () => void;
}

export function AddInstanceSheet({
  open,
  onOpenChange,
  onCreated,
  onOpenComponent,
}: AddInstanceSheetProps) {
  const client = useQueryClient();
  const confirm = useConfirm();
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [revision, setRevision] = useState("");
  const [canCreateWorker, setCanCreateWorker] = useState(false);
  const [existing, setExisting] = useState<InstanceRecord[]>([]);

  const [mode, setMode] = useState<"worker" | "external">("worker");
  const [id, setId] = useState("");
  const [label, setLabel] = useState("");
  // 托管专属
  const [autoStart, setAutoStart] = useState(false);
  const [bindProvider, setBindProvider] = useState(false);
  // 外部专属
  const [baseUrl, setBaseUrl] = useState("");
  const [managementKey, setManagementKey] = useState("");
  const [collectUsage, setCollectUsage] = useState(false);

  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!open) return;
    let closed = false;
    setLoading(true);
    setLoadError("");
    setError("");
    setId("");
    setLabel("");
    setAutoStart(false);
    setBindProvider(false);
    setBaseUrl("");
    setManagementKey("");
    setCollectUsage(false);

    void api.cpaInstances().then((listed) => {
      if (closed) return;
      const canWorker = listed.can_create_worker === true;
      setRevision(listed.config_revision ?? "");
      setCanCreateWorker(canWorker);
      setExisting(normalizeInstanceRecords(listed.instances));
      setMode(canWorker ? "worker" : "external");
    }).catch((cause) => {
      if (!closed) setLoadError(errorText(cause));
    }).finally(() => {
      if (!closed) setLoading(false);
    });

    return () => { closed = true; };
  }, [open]);

  const trimmedId = id.trim();
  const workerIdValid = /^[a-z0-9-]{1,64}$/.test(trimmedId);
  const duplicateId = Boolean(trimmedId && existing.some((row) => row.id === trimmedId));

  const canSubmit = !loading && !saving && Boolean(revision) && Boolean(trimmedId) && !duplicateId && (
    mode === "worker" ? canCreateWorker && workerIdValid : Boolean(baseUrl.trim())
  );

  async function submit() {
    if (!canSubmit) return;
    setError("");

    if (mode === "worker") {
      setSaving(true);
      try {
        const result = await api.createCPAWorker({
          id: trimmedId,
          label: label.trim(),
          auto_start: autoStart,
          bind_provider: bindProvider,
          config_revision: revision,
        });
        toast.success(`已创建托管实例 ${result.id}，请按顶部引导完成启动与凭据接入。`);
        void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
        void client.invalidateQueries({ queryKey: queryKeys.settings() });
        if (bindProvider) void client.invalidateQueries({ queryKey: queryKeys.providers() });
        onOpenChange(false);
        onCreated(result.id);
      } catch (cause) {
        setError(errorText(cause));
      } finally {
        setSaving(false);
      }
      return;
    }

    if (collectUsage) {
      const ok = await confirm({
        title: "开启逐账号用量采集？",
        message: `实例 ${trimmedId} 的用量事件读取后会从 CPA 队列移除。请确保 AMKR 独占该队列，否则其他统计工具会漏记。`,
        confirmLabel: "开启并保存",
        danger: true,
      });
      if (!ok) return;
    }

    setSaving(true);
    try {
      const nextRecords: InstanceRecord[] = [
        ...existing,
        {
          id: trimmedId,
          worker: false,
          label: label.trim(),
          base_url: baseUrl.trim(),
          management_key: managementKey.trim(),
          collect_usage: collectUsage,
        },
      ];
      await api.saveCPAInstances(revision, toInstanceMap(nextRecords));
      toast.success(`已接入外部 CPA 实例 ${trimmedId}。`);
      void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
      void client.invalidateQueries({ queryKey: queryKeys.settings() });
      onOpenChange(false);
      onCreated(trimmedId);
    } catch (cause) {
      setError(cause instanceof ApiError && cause.status === 409
        ? "配置已被其它改动更新，请关闭后重新打开再试。"
        : errorText(cause));
    } finally {
      setSaving(false);
    }
  }

  const showSubmit = !loading && !loadError && Boolean(revision) && (mode === "external" || canCreateWorker);

  return (
    <Sheet
      open={open}
      onOpenChange={(next) => { if (!saving) onOpenChange(next); }}
      title="添加 CPA 实例"
      subtitle="托管实例由 AMKR 自动分配端口和密钥；外部实例连接已运行的 CLIProxyAPI 服务。"
      width="md"
      onSave={canSubmit ? submit : undefined}
      saving={saving}
      footer={
        <>
          <Button variant="secondary" disabled={saving} onClick={() => onOpenChange(false)}>取消</Button>
          {showSubmit ? (
            <Button variant="primary" disabled={!canSubmit} loading={saving} onClick={() => void submit()}>
              {mode === "worker" ? "创建托管实例" : "保存外部实例"}
            </Button>
          ) : null}
        </>
      }
    >
      {loading ? (
        <Skeleton variant="table" className="h-44" />
      ) : loadError ? (
        <Banner tone="critical" title="读取实例配置失败">{loadError}</Banner>
      ) : (
        <div className="space-y-4">
          <Segmented
            aria-label="实例接入类型"
            value={mode}
            onValueChange={(value) => {
              setMode(value as "worker" | "external");
              setError("");
            }}
            options={[
              { value: "worker", label: "本机托管实例" },
              { value: "external", label: "外部 CPA 实例" },
            ]}
          />

          {error ? <Banner tone="critical">{error}</Banner> : null}

          {mode === "worker" ? (
            !canCreateWorker ? (
              <Banner tone="info" title="当前环境未开启本机托管">
                需要服务版本支持托管、已设置主密钥并从本机直连管理页。你仍可切换到「外部 CPA 实例」接入远端服务。
              </Banner>
            ) : (
              <div className="space-y-4">
                {onOpenComponent ? (
                  <div className="flex flex-wrap items-center justify-between gap-2 rounded-control border border-rule bg-sunken/50 px-3 py-2 text-meta">
                    <span className="text-ink-2">启动前需本机已安装 CPA Worker 运行组件。</span>
                    <Button size="sm" variant="secondary" leadingIcon={<Wrench aria-hidden className="size-3.5" />} onClick={onOpenComponent}>
                      检查运行组件
                    </Button>
                  </div>
                ) : null}

                <Field
                  label="实例 ID"
                  required
                  hint="1–64 个小写英文字母、数字或连字符。"
                  error={
                    duplicateId ? `实例 ID 已存在：${trimmedId}`
                      : id && !workerIdValid ? "实例 ID 格式不正确（仅限小写字母、数字和连字符）。"
                        : undefined
                  }
                >
                  <Input value={id} disabled={saving} onChange={(e) => setId(e.target.value)} placeholder="claude-main" />
                </Field>

                <Field label="显示名称">
                  <Input value={label} disabled={saving} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用实例 ID" />
                </Field>

                <Checkbox
                  label="下次随 AMKR 自动启动"
                  checked={autoStart}
                  disabled={saving}
                  onCheckedChange={setAutoStart}
                  description="刚创建时处于停止状态，随后可在实例工作台一键启动。"
                />

                <Checkbox
                  label="同时创建同名供应商"
                  checked={bindProvider}
                  disabled={saving}
                  onCheckedChange={setBindProvider}
                  description="自动绑定本机端口与 worker 推理密钥（默认停用，接入账号并导入模型后启用）。同名供应商已存在时创建失败。"
                />

                <p className="text-[11px] text-ink-3">
                  AMKR 自动分配空闲回环端口和独立密钥，不修改既有选路。创建后将自动进入 4 步上线引导。
                </p>
              </div>
            )
          ) : (
            <div className="space-y-4">
              <Field
                label="实例 ID"
                required
                error={duplicateId ? `实例 ID 已存在：${trimmedId}` : undefined}
              >
                <Input value={id} disabled={saving} onChange={(e) => setId(e.target.value)} placeholder="cpa-office" />
              </Field>

              <Field label="显示名称">
                <Input value={label} disabled={saving} onChange={(e) => setLabel(e.target.value)} placeholder="主力 CPA（留空使用 ID）" />
              </Field>

              <Field label="实例地址" required hint="指向外部 CPA 服务根地址。">
                <Input value={baseUrl} disabled={saving} onChange={(e) => setBaseUrl(e.target.value)} placeholder="http://127.0.0.1:8317" />
              </Field>

              <Field label="管理密钥" hint="访问 CPA 管理面（/v0/management/*）的密钥，不是模型推理 Key。">
                <Input
                  type="password"
                  autoComplete="off"
                  value={managementKey}
                  disabled={saving}
                  onChange={(e) => setManagementKey(e.target.value)}
                />
              </Field>

              <Switch
                label="逐账号用量采集"
                checked={collectUsage}
                disabled={saving}
                onCheckedChange={setCollectUsage}
                description="读取后会从 CPA 队列移除事件，请确保仅由当前 AMKR 独占该队列。"
              />
            </div>
          )}
        </div>
      )}
    </Sheet>
  );
}
