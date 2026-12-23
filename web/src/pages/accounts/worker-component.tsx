import { useState } from "react";
import { UpdateAutomationPanel } from "@/components/UpdateAutomationPanel";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { Dialog } from "@/components/ui/Dialog";
import { ApiError, request } from "@/lib/api";
import { errorText } from "@/lib/format";

interface ComponentState {
  platform: string;
  installed: boolean;
  version?: string;
  latest_version?: string;
  update_available?: boolean;
  can_rollback: boolean;
  rollback_version?: string;
  busy: boolean;
}

type Action = "read" | "check" | "install" | "rollback";

export function WorkerComponent({
  trigger,
  open: controlledOpen,
  onOpenChange,
}: {
  trigger?: (opts: { loading: boolean; open: () => void }) => React.ReactNode;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
} = {}) {
  const confirm = useConfirm();
  const [internalOpen, setInternalOpen] = useState(false);
  const [pending, setPending] = useState<Action>();
  const [state, setState] = useState<ComponentState>();
  const [error, setError] = useState("");
  const open = controlledOpen !== undefined ? controlledOpen : internalOpen;
  const setOpen = (next: boolean) => {
    setInternalOpen(next);
    onOpenChange?.(next);
  };
  const maintaining = pending === "install" || pending === "rollback";
  const install = state?.installed ? "升级" : "安装";

  async function run(action: Action) {
    if (pending) return;
    if (action === "read") {
      setState(undefined);
      setOpen(true);
    }
    if (action === "install" || action === "rollback") {
      if (!state || state.busy) return;
      const verb = action === "install" ? install : "回滚";
      const target = action === "install" ? "AMKR 官方最新稳定版" : state.rollback_version || "上一版本";
      if (!await confirm({
        title: `确认${verb} CPA Worker？`,
        confirmLabel: `确认${verb}`,
        danger: true,
        message: `将本机共享的 CPA Worker ${verb}至${target}，影响所有托管实例。请先停止全部实例，并备份凭据与配置。`,
      })) return;
    }
    setPending(action);
    setError("");
    try {
      const suffix = action === "read" ? "" : `/${action}`;
      const result = await request<ComponentState>(`/api/cpa-worker-component${suffix}`, {
        method: action === "read" ? "GET" : "POST",
        cache: "no-store",
      });
      setState(result);
    } catch (cause) {
      if (action !== "check") setState(undefined);
      setError(cause instanceof ApiError && [403, 404].includes(cause.status) && action === "read"
        ? "无法读取组件，请检查管理员权限和服务版本。"
        : errorText(cause));
    } finally {
      setPending(undefined);
    }
  }

  return <>
    {trigger
      ? trigger({ loading: pending === "read", open: () => void run("read") })
      : <Button size="sm" disabled={!!pending} onClick={() => void run("read")}>运行组件</Button>}
    <Dialog
      open={open}
      title="CPA Worker 运行组件"
      description="所有托管实例共享此组件，外部 CPA 不受影响。"
      onOpenChange={(next) => { if (!maintaining) setOpen(next); }}
      preventClose={maintaining}
      hideClose={maintaining}
      size="lg"
    >
      <div className="space-y-3 text-body text-ink-2">
        <h3 className="font-semibold text-ink">AMKR 随附组件</h3>
        {error ? <Banner tone="critical">{error}</Banner> : null}
        {pending === "read" ? <p>正在读取本机组件状态…</p> : null}
        {state ? (
          <>
            <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-5 gap-y-2 rounded-control bg-sunken p-3 [overflow-wrap:anywhere]">
              <dt>平台</dt><dd>{state.platform}</dd>
              <dt>组件版本</dt><dd>{state.installed ? state.version || "本机手工安装版" : "未安装"}</dd>
              {state.latest_version ? <><dt>最新稳定版</dt><dd>{state.latest_version}{state.update_available ? " · 可更新" : ""}</dd></> : null}
              {state.can_rollback ? <><dt>可回滚至</dt><dd>{state.rollback_version || "上一版本"}</dd></> : null}
            </dl>
            {state.busy ? <Banner tone="warn">随附组件需停止全部托管实例并等待维护完成后方可更换。</Banner> : null}
            {maintaining ? <Banner tone="info">正在维护组件，请勿关闭页面或退出 AMKR。</Banner> : null}
          </>
        ) : null}
        <div className="flex flex-wrap gap-2">
          <Button size="sm" disabled={!!pending} loading={pending === "read"} onClick={() => void run("read")}>刷新状态</Button>
          {state ? (
            <>
              <Button size="sm" disabled={!!pending} loading={pending === "check"} onClick={() => void run("check")}>检查更新</Button>
              {state.can_rollback ? (
                <Button size="sm" disabled={state.busy || !!pending} loading={pending === "rollback"} onClick={() => void run("rollback")}>
                  回滚
                </Button>
              ) : null}
              <Button
                size="sm"
                variant="primary"
                disabled={state.busy || !!pending || (state.installed && !!state.version && state.update_available === false)}
                loading={pending === "install"}
                onClick={() => void run("install")}
              >
                {install}稳定版
              </Button>
            </>
          ) : null}
        </div>
        {open ? <UpdateAutomationPanel channel="worker" disabled={!!pending} /> : null}
      </div>
    </Dialog>
  </>;
}
