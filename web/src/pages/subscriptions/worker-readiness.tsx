// 托管实例 4 步上线检查清单：把原本分散在 4 个弹窗与 2 个页面之间的上线流程，
// 收束为一条清晰的状态引导栏；全部就绪后自动隐藏，日常运维保持零干扰。

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Check, Circle, ExternalLink, KeyRound, Play, Plug, Sparkles, Wrench } from "lucide-react";
import { toast } from "sonner";
import { navigate } from "@/app/router";
import { api } from "@/lib/api";
import { cn } from "@/lib/cn";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAAccountInstance, Provider } from "@/lib/types";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";

export interface WorkerReadinessProps {
  instance: CPAAccountInstance;
  providers: Provider[];
  providerRevision?: string;
  starting: boolean;
  onStart: () => void;
  onGoCredentials: () => void;
  onGoModels: () => void;
  onOpenComponent: () => void;
}

export function WorkerReadiness({
  instance,
  providers,
  providerRevision,
  starting,
  onStart,
  onGoCredentials,
  onGoModels,
  onOpenComponent,
}: WorkerReadinessProps) {
  const confirm = useConfirm();
  const client = useQueryClient();
  const [enablingKey, setEnablingKey] = useState(false);

  const worker = instance.worker;
  if (!worker) return null;

  const isRunning = worker.state === "running";
  const accountCount = instance.accounts?.length ?? 0;
  const hasAccounts = accountCount > 0;
  const linkedIds = instance.linked_providers ?? [];
  const linkedProviders = providers.filter((p) => linkedIds.includes(p.id) || p.id === instance.id);
  const hasLinkedProvider = linkedIds.length > 0 || linkedProviders.length > 0;

  // 检查已关联的托管供应商里是否仍有默认停用的 worker key
  const disabledWorkerTarget = (() => {
    for (const p of linkedProviders) {
      const workerKey = p.keys.find((k) => k.name === "worker" && !k.enabled)
        ?? (p.keys.length === 1 && !p.keys[0].enabled ? p.keys[0] : undefined);
      if (workerKey) return { provider: p, key: workerKey };
    }
    return null;
  })();
  const keyReady = hasLinkedProvider && !disabledWorkerTarget;

  // 全部就绪时自动收起，不占空间
  if (isRunning && hasAccounts && hasLinkedProvider && keyReady) {
    return null;
  }

  const steps = [
    { id: "start", label: "启动进程", done: isRunning },
    { id: "creds", label: `接入凭据 (${accountCount})`, done: hasAccounts },
    { id: "models", label: "导入模型", done: hasLinkedProvider },
    { id: "enable", label: "启用推理 Key", done: keyReady },
  ];
  const currentIndex = steps.findIndex((s) => !s.done);

  async function enableWorkerKey() {
    if (!disabledWorkerTarget || !providerRevision || enablingKey) return;
    const { provider, key } = disabledWorkerTarget;
    const accepted = await confirm({
      title: `启用推理 Key（${provider.id} · ${key.name}）？`,
      message: `启用后 AMKR 会开始将请求路由至托管实例 ${instance.id}。请确认实例已运行且账号状态正常。`,
      confirmLabel: "确认启用",
    });
    if (!accepted) return;
    setEnablingKey(true);
    try {
      await api.updateProviderKey(providerRevision, provider.id, key.name, { enabled: true });
      toast.success(`已启用 ${provider.id} · ${key.name}，托管实例现已就绪。`);
      await Promise.all([
        queryKeys.providers(),
        queryKeys.cpaAccounts(),
        queryKeys.routes(),
      ].map((queryKey) => client.invalidateQueries({ queryKey })));
    } catch (cause) {
      toast.error(`启用推理 Key 失败：${errorText(cause)}`);
    } finally {
      setEnablingKey(false);
    }
  }

  return (
    <div className="rounded-panel border border-accent-ring/60 bg-accent-soft/45 px-3.5 py-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-meta">
          <span className="font-semibold text-ink">上线进度</span>
          {steps.map((step, index) => {
            const active = index === currentIndex;
            return (
              <span
                key={step.id}
                className={cn(
                  "inline-flex items-center gap-1.5 text-[12px]",
                  step.done ? "text-good-ink" : active ? "font-semibold text-ink" : "text-ink-3",
                )}
              >
                <span
                  className={cn(
                    "flex size-4 items-center justify-center rounded-full border text-[10px]",
                    step.done
                      ? "border-good bg-good text-white"
                      : active
                        ? "border-accent bg-accent text-on-accent"
                        : "border-rule-strong bg-panel text-ink-3",
                  )}
                >
                  {step.done ? <Check aria-hidden className="size-2.5" /> : active ? index + 1 : <Circle aria-hidden className="size-2" />}
                </span>
                {step.label}
              </span>
            );
          })}
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {currentIndex === 0 ? (
            <>
              <Button
                size="sm"
                variant="primary"
                leadingIcon={<Play aria-hidden className="size-3.5" />}
                disabled={worker.state === "disabled" || worker.state === "starting" || worker.state === "stopping"}
                loading={starting}
                onClick={onStart}
              >
                启动实例
              </Button>
              {worker.state === "failed" ? (
                <Button size="sm" variant="secondary" leadingIcon={<Wrench aria-hidden className="size-3.5" />} onClick={onOpenComponent}>
                  检查运行组件
                </Button>
              ) : null}
            </>
          ) : currentIndex === 1 ? (
            <Button size="sm" variant="primary" leadingIcon={<KeyRound aria-hidden className="size-3.5" />} onClick={onGoCredentials}>
              去授权 / 导入凭据
            </Button>
          ) : currentIndex === 2 ? (
            <Button size="sm" variant="primary" leadingIcon={<Sparkles aria-hidden className="size-3.5" />} onClick={onGoModels}>
              扫描并导入模型
            </Button>
          ) : disabledWorkerTarget ? (
            <>
              <Button
                size="sm"
                variant="primary"
                leadingIcon={<Plug aria-hidden className="size-3.5" />}
                disabled={!providerRevision}
                loading={enablingKey}
                onClick={() => void enableWorkerKey()}
              >
                一键启用推理 Key
              </Button>
              <Button
                size="sm"
                variant="secondary"
                trailingIcon={<ExternalLink aria-hidden className="size-3.5" />}
                onClick={() => navigate("providers", { id: disabledWorkerTarget.provider.id })}
              >
                前往供应商页
              </Button>
            </>
          ) : null}
        </div>
      </div>
    </div>
  );
}
