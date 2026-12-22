import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { api, request } from "@/lib/api";
import { Dialog } from "@/components/ui/Dialog";
import { errorText, formatDateTime } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAAccountsResponse, CPAWorkerAction, CPAWorkerStatus } from "@/lib/types";

const states = {
  restarting: "等待自动重启",
  stopped: "已停止", starting: "启动中", running: "运行中", stopping: "停止中", failed: "异常", disabled: "控制已禁用",
};
const actions = { start: "启动", stop: "停止", restart: "重启" };

export function WorkerControls({ id, worker }: { id: string; worker: CPAWorkerStatus }) {
  const confirm = useConfirm();
  const client = useQueryClient();
  const [pending, setPending] = useState<CPAWorkerAction | null>(null);
  const { state, pid, error } = worker;
  const canStart = state === "stopped" || state === "failed";
  const canStop = state === "running" || state === "restarting";
  const [diagnostics, setDiagnostics] = useState<{worker: CPAWorkerStatus; healthy?: boolean; events: {at:string;message:string}[]} | null>(null);
  const [checking,setChecking] = useState(false);
  async function check() {
    setChecking(true);
    try {
      setDiagnostics(await request(`/api/cpa-instances/${encodeURIComponent(id)}/worker/diagnostics`));
    } catch (e) { toast.error(errorText(e)); } finally { setChecking(false); }
  }

  async function control(action: CPAWorkerAction) {
    if (pending || !(action === "start" ? canStart : canStop)) return;
    const verb = actions[action];
    if (action !== "start" && !await confirm({
      title: `${verb}托管实例？`,
      message: `${verb}本机实例 ${id} 可能中断正在进行的请求，不会删除账号凭据。`,
      confirmLabel: `确认${verb}`,
      danger: true,
    })) return;
    setPending(action);
    const queryKey = queryKeys.cpaAccounts();
    try {
      const result = await api.controlCPAWorker(id, action);
      // 即使后续整页读取失败，也保留操作刚返回的进程状态。
      client.setQueryData<CPAAccountsResponse>(queryKey, (old) => old && ({
        ...old, instances: old.instances?.map((entry) => entry.id === id ? { ...entry, worker: result } : entry),
      }));
      if (result.state === "failed") toast.error(result.error || `实例 ${id} ${verb}失败`);
    } catch (err) {
      toast.error(`${verb}实例 ${id} 失败：${errorText(err)}`);
    } finally {
      // 重启失败时原进程可能已停止，不能继续依据旧状态放行操作。
      await client.invalidateQueries({ queryKey });
      setPending(null);
    }
  }

  return (
    <div className="flex flex-wrap items-center gap-2 border-b border-rule px-4 py-2 text-meta text-ink-3">
      <span>本机托管</span>
      <Badge tone={state === "failed" ? "critical" : canStop ? "good" : "neutral"}>{states[state]}</Badge>
      {pid ? <span className="tabular-nums">PID {pid}</span> : null}
      <div className="ml-auto flex gap-1">
        <Button size="sm" disabled={state === "disabled"} loading={checking} onClick={() => void check()}>诊断</Button>
        {(["start", "restart", "stop"] as const).map((action) => (
          <Button key={action} size="sm" variant={action === "stop" ? "danger-ghost" : "secondary"}
            disabled={!!pending || !(action === "start" ? canStart : canStop)} loading={pending === action}
            onClick={() => void control(action)}>{actions[action]}</Button>
        ))}
      </div>
      {diagnostics && <Dialog open title={`运行诊断 · ${id}`} description="仅检查本机进程身份和响应，不发起推理。保留最近 50 条运行事件。" onOpenChange={() => setDiagnostics(null)}>
        <p>{states[diagnostics.worker.state]}{diagnostics.healthy != null && (diagnostics.healthy ? " · 身份验证通过" : " · 无响应或身份不匹配")}</p>
        <ol className="my-3 max-h-72 space-y-1 overflow-auto text-meta tabular-nums">
          {diagnostics.events.map((event,i) => <li key={i}><time className="mr-2 text-ink-3">{formatDateTime(event.at)}</time>{event.message}</li>)}
        </ol>
        <Button loading={checking} onClick={() => void check()}>重新检查</Button>
      </Dialog>}
      {error ? <p className="w-full break-words text-critical-ink">{error}</p> : null}
      {state === "disabled" && <p className="w-full">仅可在开启本机运维功能后从本机控制托管实例。</p>}
    </div>
  );
}
