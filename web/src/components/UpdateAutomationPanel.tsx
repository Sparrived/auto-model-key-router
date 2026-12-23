import { useEffect, useState, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError } from "@/lib/api";
import { errorText, formatDateTime } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { UpdateAction, UpdateArtifact, UpdateAutomation, UpdateChannel, UpdatePolicy } from "@/lib/types";
import { Badge } from "./ui/Badge";
import { Banner } from "./ui/Banner";
import { Button } from "./ui/Button";
import { useConfirm } from "./ui/ConfirmProvider";
import { Field } from "./ui/Field";
import { Input } from "./ui/Input";
import { Select } from "./ui/Select";
import { Switch } from "./ui/Switch";

const phases: Record<string, string> = {
  idle: "待检查", checking: "检查中", available: "发现新版本", current: "已是最新",
  installing: "安装中", deferred: "已延后", failed: "更新失败", rolled_back: "已回滚",
  rollback_failed: "回滚失败", pending: "等待执行", restarting: "重启中", succeeded: "更新成功",
  checked: "检查完成", cancelled: "已取消", blocked: "条件不满足",
};
const sources: Record<string, string> = {
  independent: "独立 Worker", bundled: "随 AMKR 发布", native: "原生程序", compose: "Docker Compose",
};
const active = (phase?: string) => ["checking", "installing", "pending", "restarting"].includes(phase || "");
const modeNames = { off: "关闭", check: "仅检查", patch: "自动安装补丁" };

function describeArtifact(artifact?: UpdateArtifact) {
  if (!artifact) return "暂不可用";
  return [sources[artifact.source] || artifact.source || "来源未知", artifact.asset_version, artifact.protocol ? `协议 v${artifact.protocol}` : null,
    [artifact.os, artifact.arch].filter(Boolean).join("/")].filter(Boolean).join(" · ");
}

function problem(cause: unknown) {
  if (cause instanceof ApiError) {
    if (cause.status === 403) return "没有更新权限，请使用管理员凭据。";
    if (cause.status === 409) return cause.detail || "状态发生变化，请刷新后重试。";
    if (cause.status === 0) return "暂时无法连接服务，若正在重启，请稍后刷新状态。";
  }
  return errorText(cause);
}

function validate(policy: UpdatePolicy) {
  if (!Number.isInteger(policy.interval_minutes) || policy.interval_minutes < 5 || policy.interval_minutes > 1440) return "检查间隔应为 5–1440 分钟的整数。";
  if (!!policy.window_start !== !!policy.window_end) return "请同时填写维护窗口的起止时间，或同时留空。";
  if (policy.window_start && policy.window_start === policy.window_end) return "维护窗口起止时间不能相同。";
  try {
    new Intl.DateTimeFormat("zh-CN", { timeZone: policy.timezone });
  } catch {
    return "请填写有效的 IANA 时区，例如 Asia/Shanghai。";
  }
  return "";
}

// 维护窗口按指定时区解释；单次延后是绝对时间，明确使用 UTC，避免依赖浏览器时区。
function asUTC(value?: string) {
  if (!value || !Number.isFinite(Date.parse(value))) return "";
  return new Date(value).toISOString().slice(0, 16);
}

function UpdateReadings({ data, worker }: { data: UpdateAutomation; worker: boolean }) {
  const { candidate, installed } = data;
  const rows = [
    ["宿主版本", data.host_version || (!worker ? data.current : "")],
    ...(worker ? [["CPA SDK 实际版本", data.current || installed?.sdk_version]] : []),
    ["当前来源与平台", describeArtifact(installed)],
    ["候选版本", (worker && candidate?.sdk_version) || candidate?.asset_version || candidate?.tag || "暂无"],
    ...(data.latest ? [["最新发布", data.latest]] : []),
    ...(candidate ? [["候选来源与平台", describeArtifact(candidate)]] : []),
    ["最近检查", formatDateTime(data.last_check)], ["下次检查", formatDateTime(data.next_check)],
    ["最近成功", formatDateTime(data.last_success)], ["最近失败", formatDateTime(data.last_failure)],
  ];
  return <>
    <dl className="grid min-w-0 gap-2 rounded-control bg-sunken p-3 text-meta sm:grid-cols-2">
      {rows.map(([label, value]) => <div key={label} className="min-w-0">
        <dt className="text-ink-3">{label}</dt><dd className="break-words font-medium text-ink">{value || "未知"}</dd>
      </div>)}
    </dl>
    {candidate ? <details className="text-meta">
      <summary className="cursor-pointer text-ink-2">候选发布信息</summary>
      <div className="mt-1 break-all font-mono text-ink-3">{candidate.tag} · {candidate.asset}<br />{candidate.digest}</div>
    </details> : null}
    {data.disabled_reason || !data.installable ? <Banner tone="warn">{data.disabled_reason || "当前环境不支持自动安装，请检查运行条件和权限。"}</Banner> : null}
    {data.reason ? <Banner tone={data.phase.includes("failed") ? "critical" : "info"}>{data.phase === "deferred" ? "延后原因：" : ""}{data.reason}</Banner> : null}
    {data.rollback ? <Banner tone={data.phase === "rollback_failed" ? "critical" : "neutral"}>回滚结果：{data.rollback}</Banner> : null}
    {data.quarantined ? <Banner tone="warn">失败隔离：{data.quarantined}</Banner> : null}
  </>;
}

interface Props {
  channel: UpdateChannel;
  legacy?: (hasPolicy: boolean) => ReactNode;
  disabled?: boolean;
}

export function UpdateAutomationPanel({ channel, legacy, disabled }: Props) {
  const worker = channel === "worker";
  const client = useQueryClient();
  const confirm = useConfirm();
  const queryKey = queryKeys.updateAutomation(channel);
  const [pending, setPending] = useState<UpdateAction | "save">();
  const [draft, setDraft] = useState<{ revision: number; policy: UpdatePolicy }>();
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  const [submitted, setSubmitted] = useState(false);
  const query = useQuery({
    queryKey,
    queryFn: () => api.updateAutomation(channel),
    retry: false,
    gcTime: 0,
    refetchInterval: q => {
      if (q.state.error instanceof ApiError && [401, 403, 404].includes(q.state.error.status)) return false;
      if (active(q.state.data?.phase)) return 2000;
      return q.state.data?.policy && q.state.data.policy.mode !== "off" ? 30000 : false;
    },
  });
  // POST 被接收后服务端调度才开始，第一份响应可能仍是上个阶段。只重读，不重放写操作。
  const { refetch } = query;
  useEffect(() => {
    if (!submitted) return;
    const timer = window.setTimeout(() => { setSubmitted(false); void refetch(); }, 1000);
    return () => window.clearTimeout(timer);
  }, [submitted, refetch]);
  const data = query.data;
  // 旧版只走已有入口；拒绝访问不降级到另一安装路径。
  if (query.error instanceof ApiError && [404, 405, 501].includes(query.error.status)) return <>{legacy?.(false)}</>;
  if (query.isPending) return <p className="text-meta text-ink-3">读取更新策略中…</p>;
  if (!data?.policy || query.error instanceof ApiError && [401, 403].includes(query.error.status)) {
    return <Banner tone="critical" action={<Button size="sm" onClick={() => void query.refetch()}>重试</Button>}>
      {query.error ? problem(query.error) : "当前服务未提供自动更新策略。"}
    </Banner>;
  }
  const policy = draft?.policy ?? data.policy;
  const dirty = !!draft && JSON.stringify(draft.policy) !== JSON.stringify(data.policy);
  const conflict = dirty && draft?.revision !== data.revision;
  const busy = !!disabled || !!pending || active(data.phase) || !!query.error || submitted;
  const issue = validate(policy);
  const blocked = data.phase === "rollback_failed";
  const notExclusive = worker && !data.policy.exclusive_worker;
  const candidate = data.candidate;
  const target = (worker && candidate?.sdk_version) || candidate?.asset_version || candidate?.tag;
  const title = worker ? "独立 Worker 更新" : "主程序更新";
  const edit = (change: Partial<UpdatePolicy>) => {
    setDraft({ revision: draft?.revision ?? data.revision, policy: { ...policy, ...change } });
    setSaved(false);
  };

  async function run(action: UpdateAction | "save") {
    if (!data || busy) return;
    const dangerous = action !== "check" && action !== "save";
    if (dangerous) {
      const verb = action === "clear" ? "解除隔离" : action === "rollback" ? "回滚" : "安装";
      const message = action === "clear" ? "解除后，自动策略可能再次尝试安装该版本。" : worker
        ? `将${verb}${action === "install" ? ` ${target}` : "到上一可用版本"}，影响所有托管实例。请先备份配置及凭据。`
        : `将安装 ${target} 并重启 AMKR，服务可能短暂中断。请先备份配置。`;
      if (!await confirm({ title: `${title} · 确认${verb}？`, message, confirmLabel: `确认${verb}`, danger: true })) return;
      const latest = client.getQueryData<UpdateAutomation>(queryKey);
      if (!latest || latest.revision !== data.revision || latest.candidate?.digest !== candidate?.digest || latest.quarantined !== data.quarantined || latest.current !== data.current || active(latest.phase)) {
        setError("版本或更新状态已变化，请刷新后重新确认。");
        return;
      }
    }
    setPending(action);
    setError("");
    setSaved(false);
    try {
      await client.cancelQueries({ queryKey });
      const result = action === "save" ? await api.saveUpdatePolicy(channel, policy, data.revision) : await api.runUpdate(channel, action);
      client.setQueryData(queryKey, result);
      if (action === "save") {
        setDraft(undefined);
        setSaved(true);
      } else if (result.phase === data.phase && result.last_check === data.last_check && result.quarantined === data.quarantined) {
        setSubmitted(true);
      }
      if (action === "install" || action === "rollback") {
        void client.invalidateQueries({ queryKey: worker ? queryKeys.cpaAccounts() : queryKeys.tool() });
      }
    } catch (cause) {
      setError(problem(cause));
      if (cause instanceof ApiError && cause.isConflict) void query.refetch();
    } finally {
      setPending(undefined);
    }
  }

  return <section aria-label={title} className="mt-3 min-w-0 space-y-3 border-t border-rule pt-3 text-body text-ink-2 [overflow-wrap:anywhere]">
    <div className="flex flex-wrap items-center gap-2">
      <h3 className="font-semibold text-ink">{title}</h3>
      <Badge tone={data.phase.includes("failed") ? "critical" : "accent"}>{phases[data.phase] || data.phase}</Badge>
      <span className="text-meta text-ink-3">{modeNames[data.policy.mode]} · 检查记录为北京时间</span>
    </div>
    <UpdateReadings data={data} worker={worker} />
    <div className="flex flex-wrap gap-2">
      <Button size="sm" disabled={!!pending || query.isFetching} onClick={() => { setError(""); void query.refetch(); }}>刷新更新状态</Button>
      <Button size="sm" disabled={busy || blocked} loading={pending === "check"} onClick={() => void run("check")}>{worker ? "检查独立版本" : "检查更新"}</Button>
      {data.installable && candidate ? <Button size="sm" variant="primary" loading={pending === "install"}
        disabled={busy || dirty || blocked || (!!data.quarantined && data.quarantined === target) || !!data.policy.locked || notExclusive} onClick={() => void run("install")}>{worker ? "安装独立版本" : "立即更新"}</Button> : null}
      {worker && data.can_rollback ? <Button size="sm" disabled={busy || dirty || blocked || !data.installable || notExclusive} loading={pending === "rollback"} onClick={() => void run("rollback")}>回滚独立版本</Button> : null}
      {data.quarantined || blocked ? <Button size="sm" disabled={busy || dirty} loading={pending === "clear"} onClick={() => void run("clear")}>解除隔离</Button> : null}
    </div>
    {!worker && data.installed?.source === "native" && !blocked && !data.quarantined && !data.policy.locked ? (
      <fieldset disabled={busy || dirty} className="min-w-0 border-l-2 border-rule pl-3">
        <legend className="text-meta text-ink-3">手动跨版本升级 · 不受自动补丁范围限制</legend>
        {legacy?.(true)}
      </fieldset>
    ) : null}
    {error || query.error ? <Banner tone="critical">{error || problem(query.error)}</Banner> : null}
    <fieldset disabled={!!pending || disabled} className="grid min-w-0 gap-3 sm:grid-cols-2">
      <Field label="自动策略">
        <Select value={policy.mode} onChange={e => edit({ mode: e.target.value as UpdatePolicy["mode"] })}>
          {Object.entries(modeNames).map(([k, label]) => <option key={k} value={k}>{label}</option>)}
        </Select>
      </Field>
      <Field label="检查间隔（分钟）"><Input type="number" min={5} max={1440} value={policy.interval_minutes || ""} onChange={e => edit({ interval_minutes: Number(e.target.value) })} /></Field>
      <Field label="维护窗口开始"><Input type="time" value={policy.window_start ?? ""} onChange={e => edit({ window_start: e.target.value })} /></Field>
      <Field label="维护窗口结束"><Input type="time" value={policy.window_end ?? ""} onChange={e => edit({ window_end: e.target.value })} /></Field>
      <Field label="维护时区" hint="起止时间均留空表示不限时段，可跨夜。"><Input value={policy.timezone ?? "UTC"} placeholder="Asia/Shanghai" onChange={e => edit({ timezone: e.target.value })} /></Field>
      <Field label="延后至（UTC）" hint="留空取消延后。"><Input type="datetime-local" value={asUTC(policy.defer_until)} onChange={e => edit({ defer_until: e.target.value ? `${e.target.value}:00Z` : "" })} /></Field>
      <Switch checked={!!policy.locked} label="锁定当前版本" description="锁定后仍可检查，暂停安装。" onCheckedChange={locked => edit({ locked })} />
      {worker ? <Switch checked={!!policy.exclusive_worker} label="确认 Worker 仅由网关使用，且数据目录已持久化" description="未确认时仍可检查，但不能在线协调切换。" onCheckedChange={exclusive_worker => edit({ exclusive_worker })} /> : null}
    </fieldset>
    {policy.mode === "patch" ? <p className="text-meta text-warn-ink">自动补丁在满足条件时直接安装，无需逐次确认。{worker ? "可能重启托管实例。" : "可能重启主程序。"}</p> : null}
    {issue ? <Banner tone="warn">{issue}</Banner> : null}
    {conflict ? <Banner tone="warn">策略已被其他操作修改，请放弃草稿后重新编辑。</Banner> : null}
    <div className="flex flex-wrap items-center gap-2">
      <Button size="sm" variant="primary" disabled={!dirty || conflict || busy || !!issue} loading={pending === "save"} onClick={() => void run("save")}>保存策略</Button>
      {dirty ? <Button size="sm" disabled={!!pending} onClick={() => { setDraft(undefined); setError(""); }}>放弃草稿</Button> : null}
      {saved ? <span className="text-meta text-good-ink">策略已保存</span> : null}
    </div>
    <details className="text-meta">
      <summary className="cursor-pointer font-medium text-ink">更新历史（{data.history?.length ?? 0}）</summary>
      {data.history?.length ? <ol className="mt-2 max-h-56 divide-y divide-rule overflow-y-auto">
        {data.history.map((event, index) => <li key={`${event.at}-${index}`} className="py-2"><time className="mr-2 text-ink-3">{formatDateTime(event.at)}</time>{phases[event.phase] || event.phase} · <span>{event.message}</span></li>)}
      </ol> : <p className="mt-2 text-ink-3">暂无更新记录。</p>}
    </details>
  </section>;
}
