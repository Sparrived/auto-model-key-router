// 订阅管理 · Tab 3：凭据与模型（仅本机托管实例）
// 将原本藏在「启动后冒出一行按钮 → 两个独立 Dialog」里的凭据授权与模型发现整合为内联工作区，
// 且凭据变更后在提示条内直接提供「立即重启实例生效」按钮，彻底打通最后一公里。

import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { ExternalLink, KeyRound, Play, RotateCw, Search, Sparkles, Trash2, Upload } from "lucide-react";
import { toast } from "sonner";
import { navigate } from "@/app/router";
import { ApiError, request } from "@/lib/api";
import { ProviderIcon } from "@/lib/brand-icons";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAAccount, CPAAccountInstance } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { Empty } from "@/components/ui/Empty";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Panel } from "@/components/ui/Panel";

type OAuthProvider = "claude" | "codex";
type OAuthSession = { provider: OAuthProvider; state: string; url: string };
type CredentialResult = { status: "wait" | "ok" | "error"; restart_required?: boolean };
interface ModelCatalog { models: string[]; provider: string; key: string; config_revision: string }

function postCredential<T>(id: string, action: string, body: unknown) {
  return request<T>(`/api/cpa-instances/${encodeURIComponent(id)}/credentials/${action}`, {
    method: "POST",
    body,
    cache: "no-store",
  });
}

// 仅允许用户主动打开厂商授权页。不要把后端任意 URL 当作可信跳转。
function safeLogin({ url, state, provider }: OAuthSession): boolean {
  try {
    const u = new URL(url);
    const valid = provider === "claude"
      ? u.origin === "https://claude.ai" && u.pathname === "/oauth/authorize"
      : u.origin === "https://auth.openai.com" && u.pathname === "/oauth/authorize";
    return valid && !u.username && !u.password && !!state
      && u.searchParams.getAll("state").length === 1 && u.searchParams.get("state") === state;
  } catch {
    return false;
  }
}

// 错误正文有可能包含回调码或上传内容，仅显示固定提示。
function credentialFailure(cause: unknown): string {
  if (cause instanceof ApiError) {
    if ([401, 403, 404].includes(cause.status)) return "请从本机直连并检查主密钥、运维开关及 Worker 状态。";
    if (cause.status === 409) return "凭据已存在或状态已变化，请检查文件名、刷新账号列表或重新授权。";
    if (cause.status === 422) return "输入格式不受支持，请检查回调地址或标准 CPA 凭据文件。";
  }
  return "操作未完成，请检查 Worker 状态与输入后重试。";
}

export interface InstanceWorkerTabProps {
  instance: CPAAccountInstance;
  starting: boolean;
  restarting: boolean;
  onStart: () => void;
  onRestart: () => void;
}

export function InstanceWorkerTab({
  instance,
  starting,
  restarting,
  onStart,
  onRestart,
}: InstanceWorkerTabProps) {
  const client = useQueryClient();
  const confirm = useConfirm();
  const id = instance.id;
  const accounts: CPAAccount[] = instance.accounts ?? [];
  const running = instance.worker?.state === "running";

  // —— 凭据状态 ——
  const callbackRef = useRef<HTMLInputElement>(null);
  const [session, setSession] = useState<OAuthSession>();
  const [credBusy, setCredBusy] = useState(false);
  const [credError, setCredError] = useState("");
  const [credNotice, setCredNotice] = useState("");
  const [needsRestart, setNeedsRestart] = useState(false);

  // —— 模型发现状态 ——
  const modelsPath = `/api/cpa-instances/${encodeURIComponent(id)}/worker/models`;
  const [catalog, setCatalog] = useState<ModelCatalog>();
  const [modelSearch, setModelSearch] = useState("");
  const [selectedModels, setSelectedModels] = useState<string[]>([]);
  const [prefix, setPrefix] = useState("");
  const [bindProvider, setBindProvider] = useState(false);
  const [modelBusy, setModelBusy] = useState(false);
  const [modelError, setModelError] = useState("");

  useEffect(() => {
    if (!session || credBusy) return;
    let closed = false;
    let timer: ReturnType<typeof setTimeout>;
    let attempts = 0;
    const poll = async () => {
      try {
        const result = await postCredential<CredentialResult>(id, "status", { state: session.state });
        if (closed) return;
        if (result.status === "wait" && ++attempts < 150) {
          timer = setTimeout(poll, 2000);
          return;
        }
        setSession(undefined);
        setCredNotice("");
        if (result.status !== "ok") {
          setCredError("授权失败或等待超时，请重新发起登录。");
          return;
        }
        setCredError("");
        setCredNotice("授权成功。若账号列表尚未出现，请立即重启此托管实例。");
        setNeedsRestart(true);
        void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
      } catch (cause) {
        if (closed) return;
        setSession(undefined);
        setCredNotice("");
        setCredError(credentialFailure(cause));
      }
    };
    timer = setTimeout(poll, 2000);
    return () => { closed = true; clearTimeout(timer); };
  }, [session, id, client, credBusy]);

  if (!running) {
    return (
      <Panel>
        <Empty
          title="托管实例尚未运行"
          description="启动本机托管实例后，即可在此发起 Claude / Codex 官方授权、导入凭据文件并扫描可用模型。"
          action={
            <Button
              variant="primary"
              leadingIcon={<Play aria-hidden className="size-3.5" />}
              disabled={instance.worker?.state === "disabled" || instance.worker?.state === "starting"}
              loading={starting}
              onClick={onStart}
            >
              启动托管实例
            </Button>
          }
        />
      </Panel>
    );
  }

  async function performCred(task: () => Promise<void>) {
    if (credBusy) return;
    setCredBusy(true);
    setCredNotice("");
    setCredError("");
    try {
      await task();
    } catch (cause) {
      setCredError(credentialFailure(cause));
    } finally {
      setCredBusy(false);
    }
  }

  function startLogin(provider: OAuthProvider) {
    return performCred(async () => {
      const { url, state } = await postCredential<OAuthSession>(id, "login", { provider });
      const next = { url, state, provider };
      if (!safeLogin(next)) {
        setCredError("授权地址或会话校验失败，已阻止打开。");
        return;
      }
      setSession(next);
    });
  }

  function submitCallback() {
    if (!session || !callbackRef.current) return;
    const url = callbackRef.current.value.trim();
    callbackRef.current.value = "";
    return performCred(async () => {
      const { provider, state } = session;
      let u: URL;
      try { u = new URL(url); } catch { setCredError("请粘贴本次授权返回的完整本机回调地址。"); return; }
      const expected = provider === "claude" ? "http://localhost:54545/callback" : "http://localhost:1455/auth/callback";
      if (u.origin + u.pathname !== expected || u.username || u.password
        || u.searchParams.getAll("state").length !== 1 || u.searchParams.get("state") !== state
        || u.searchParams.getAll("code").length !== 1 || !u.searchParams.get("code")) {
        setCredError("请粘贴本次授权返回的完整本机回调地址。");
        return;
      }
      const result = await postCredential<CredentialResult>(id, "callback", { provider, state, url });
      if (result.status === "wait") setCredNotice("回调已提交，等待授权结果。");
      else setCredError("回调未被接受，请重试。");
    });
  }

  function changeCredential(action: "import" | "delete", name: string, file?: File, authIndex?: string) {
    return performCred(async () => {
      if (file && (!file.size || file.size > 128 * 1024)) {
        setCredError("请选择单个非空 JSON 凭据文件，最大 128 KiB。");
        return;
      }
      if (file && (!/^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,174}\.json$/.test(name) || name.includes("..")
        || /^(con|prn|aux|nul|com[1-9]|lpt[1-9])\./i.test(name))) {
        setCredError("请使用以字母或数字开头的安全 .json 文件名。");
        return;
      }
      const verb = action === "import" ? "导入" : "删除";
      const ok = await confirm({
        title: `${verb}本机凭据？`,
        danger: true,
        confirmLabel: `确认${verb}`,
        message: file
          ? `将 ${name} 发送给本机实例 ${id}。请确认文件来源可信。`
          : `从 ${id} 删除 ${name}，此操作无法撤销。请先备份并确认账号。`,
      });
      if (!ok) return;
      let credential: unknown;
      if (file) {
        try { credential = JSON.parse(await file.text()); } catch { setCredError("无法读取 JSON 文件。"); return; }
        if (!credential || typeof credential !== "object" || Array.isArray(credential) || !("type" in credential)
          || (credential.type !== "claude" && credential.type !== "codex") || !("access_token" in credential)
          || typeof credential.access_token !== "string" || !credential.access_token.trim()) {
          setCredError("仅支持单个含 access_token 的 Claude 或 Codex 凭据对象。");
          return;
        }
      }
      const result = await postCredential<CredentialResult>(id, action, file ? { name, credential } : { name, auth_index: authIndex });
      if (result.status !== "ok") {
        setCredError("凭据变更未完成。");
        return;
      }
      setCredNotice(`凭据已${verb}，需重启此托管实例以重新加载账号。`);
      setNeedsRestart(true);
      void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
    });
  }

  async function discoverModels() {
    if (modelBusy) return;
    setModelBusy(true);
    setModelError("");
    try {
      const next = await request<ModelCatalog>(modelsPath);
      setCatalog(next);
      setSelectedModels([]);
      setPrefix("");
      setBindProvider(false);
      setModelSearch("");
    } catch (e) {
      setModelError(errorText(e));
    } finally {
      setModelBusy(false);
    }
  }

  async function importModels() {
    if (modelBusy || !catalog || !selectedModels.length) return;
    setModelBusy(true);
    setModelError("");
    try {
      const result = await request<{ imported: number }>(`${modelsPath}/import`, {
        method: "POST",
        body: {
          config_revision: catalog.config_revision,
          models: selectedModels,
          prefix: prefix.trim(),
          bind_provider: bindProvider,
        },
      });
      toast.success(`已导入 ${result.imported} 个模型，请确认对应供应商 Key 已启用。`);
      setCatalog(undefined);
      setSelectedModels([]);
      for (const queryKey of [queryKeys.models(), queryKeys.providers(), queryKeys.settings(), queryKeys.cpaAccounts()]) {
        void client.invalidateQueries({ queryKey });
      }
    } catch (e) {
      setModelError(errorText(e));
    } finally {
      setModelBusy(false);
    }
  }

  const visibleCatalogModels = (catalog?.models ?? []).filter((m) =>
    !modelSearch.trim() || m.toLowerCase().includes(modelSearch.trim().toLowerCase()),
  );

  return (
    <div className="space-y-4">
      {/* 上半区：账号凭据接入与管理 */}
      <Panel
        title="账号凭据"
        description="仅本机直连运维可用；请勿分享授权链接、回调地址或凭据文件。"
        actions={
          !session ? (
            <div className="flex flex-wrap gap-1.5">
              <Button size="sm" variant="secondary" leadingIcon={<KeyRound aria-hidden className="size-3.5" />} disabled={credBusy} onClick={() => void startLogin("claude")}>
                Claude 授权
              </Button>
              <Button size="sm" variant="secondary" leadingIcon={<KeyRound aria-hidden className="size-3.5" />} disabled={credBusy} onClick={() => void startLogin("codex")}>
                Codex 授权
              </Button>
            </div>
          ) : null
        }
      >
        <div className="space-y-3">
          {credError ? <Banner tone="critical">{credError}</Banner> : null}
          {credNotice ? (
            <Banner
              tone="info"
              action={needsRestart ? (
                <Button
                  size="sm"
                  variant="primary"
                  leadingIcon={<RotateCw aria-hidden className="size-3.5" />}
                  loading={restarting}
                  onClick={() => {
                    setNeedsRestart(false);
                    onRestart();
                  }}
                >
                  立即重启实例生效
                </Button>
              ) : null}
            >
              {credNotice}
            </Banner>
          ) : null}

          {session ? (
            <div className="space-y-3 rounded-control border border-accent-ring/50 bg-accent-soft/35 p-3.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <a
                  className="inline-flex items-center gap-1.5 text-dense font-semibold text-accent hover:underline"
                  href={session.url}
                  target="_blank"
                  rel="noopener noreferrer"
                  referrerPolicy="no-referrer"
                >
                  打开 {session.provider === "claude" ? "Claude" : "Codex"} 官方授权页
                  <ExternalLink aria-hidden className="size-3.5" />
                </a>
                <Button size="sm" variant="ghost" disabled={credBusy} onClick={() => { setSession(undefined); setCredError(""); setCredNotice(""); }}>
                  取消等待
                </Button>
              </div>
              <p className="text-meta text-ink-3">正在监听本机回环回调；若浏览器未自动跳转，可粘贴完整回调地址手动完成。</p>
              <div className="flex flex-wrap items-end gap-2">
                <div className="min-w-[240px] flex-1">
                  <Field label="手动回调地址">
                    <Input type="password" autoComplete="off" disabled={credBusy} ref={callbackRef} placeholder="http://localhost:.../callback?state=...&code=..." />
                  </Field>
                </div>
                <Button size="sm" variant="secondary" disabled={credBusy} onClick={() => void submitCallback()}>
                  提交回调
                </Button>
              </div>
            </div>
          ) : (
            <label className="flex cursor-pointer items-center justify-between gap-3 rounded-control border border-dashed border-rule-strong bg-sunken/40 px-3.5 py-2.5 transition-colors hover:border-accent/60 hover:bg-hover">
              <div className="flex min-w-0 items-center gap-2.5">
                <Upload aria-hidden className="size-4 shrink-0 text-ink-3" />
                <div className="min-w-0">
                  <div className="text-meta font-medium text-ink">导入标准 Claude / Codex JSON 凭据文件</div>
                  <div className="text-[11px] text-ink-3">单个含 access_token 的 JSON 对象，最大 128 KiB；导入后需重启实例。</div>
                </div>
              </div>
              <span className="shrink-0 rounded-control border border-rule-strong bg-panel px-2.5 py-1 text-meta text-ink">选择文件</span>
              <input
                type="file"
                aria-label="导入凭据"
                className="sr-only"
                disabled={credBusy}
                accept=".json,application/json"
                onChange={(event) => {
                  const file = event.target.files?.[0];
                  event.target.value = "";
                  if (file) void changeCredential("import", file.name, file);
                }}
              />
            </label>
          )}

          {accounts.length ? (
            <div className="divide-y divide-rule overflow-hidden rounded-control border border-rule">
              {accounts.map((account, idx) => {
                const name = account.name ?? "";
                const auth = String(account.auth_index ?? "");
                return (
                  <div key={`${auth}-${idx}`} className="flex items-center justify-between gap-2 bg-panel px-3 py-2 text-meta">
                    <div className="flex min-w-0 items-center gap-2">
                      <ProviderIcon id={account.provider} baseUrl={instance.base_url} size={14} className="shrink-0 text-ink-3" />
                      <span className="truncate font-mono text-ink" title={name}>{name || "未命名凭据"}</span>
                      {account.label && account.label !== name ? <Badge tone="neutral">{account.label}</Badge> : null}
                    </div>
                    <Button
                      size="sm"
                      variant="danger-ghost"
                      leadingIcon={<Trash2 aria-hidden className="size-3.5" />}
                      disabled={credBusy || !name || !auth}
                      aria-label={`删除 ${name}`}
                      onClick={() => void changeCredential("delete", name, undefined, auth)}
                    >
                      删除
                    </Button>
                  </div>
                );
              })}
            </div>
          ) : (
            <p className="text-meta text-ink-3">当前尚未加载任何凭据文件。</p>
          )}
        </div>
      </Panel>

      {/* 下半区：模型发现与导入 */}
      <Panel
        title="模型目录发现与导入"
        description="仅新增选中的模型，不覆盖同名路由或别名，不修改既有选路。"
        actions={
          <Button
            size="sm"
            variant="secondary"
            leadingIcon={<Sparkles aria-hidden className="size-3.5" />}
            loading={modelBusy && !catalog}
            onClick={() => void discoverModels()}
          >
            {catalog ? "重新扫描" : "扫描可用模型"}
          </Button>
        }
      >
        <div className="space-y-3">
          {modelError ? <Banner tone="critical">{modelError}</Banner> : null}
          {!catalog ? (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-control bg-sunken/45 px-3 py-2.5 text-meta text-ink-2">
              <span>点击右上角「扫描可用模型」从运行中的托管实例拉取模型清单并批量导入。</span>
              {instance.linked_providers?.length ? (
                <button
                  type="button"
                  className="text-accent hover:underline"
                  onClick={() => navigate("providers", { id: instance.linked_providers![0] })}
                >
                  查看已绑定供应商 ↗
                </button>
              ) : null}
            </div>
          ) : (
            <div className="space-y-3">
              {catalog.provider ? (
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-control bg-sunken/50 px-3 py-2 text-meta">
                  <span>导入目标：<span className="font-mono font-medium text-ink">{catalog.provider} / {catalog.key}</span>（保留原启用状态）</span>
                  <button type="button" className="text-accent hover:underline" onClick={() => navigate("providers", { id: catalog.provider })}>
                    前往供应商检查 ↗
                  </button>
                </div>
              ) : (
                <Checkbox
                  checked={bindProvider}
                  onCheckedChange={setBindProvider}
                  label={`同时创建同名供应商 ${id}`}
                  description="推理 Key 默认停用，请在确认账号就绪后手动启用。"
                />
              )}

              <div className="grid gap-3 sm:grid-cols-2">
                <Field label="筛选发现的模型">
                  <Input
                    size="sm"
                    leadingIcon={<Search aria-hidden className="size-3.5" />}
                    value={modelSearch}
                    onChange={(e) => setModelSearch(e.target.value)}
                    placeholder="过滤模型 ID…"
                  />
                </Field>
                <Field label="本地模型前缀（可选）" hint="用于避开重名冲突，单次最多导入 100 个。">
                  <Input size="sm" value={prefix} maxLength={64} onChange={(e) => setPrefix(e.target.value)} placeholder="如 cpa-" />
                </Field>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-2 text-meta">
                <span className="font-mono text-[11px] text-ink-3">
                  已选 {selectedModels.length} / 100（共发现 {catalog.models.length} 个）
                </span>
                <div className="flex items-center gap-1.5">
                  <Button
                    size="sm"
                    variant="ghost"
                    disabled={!visibleCatalogModels.length || modelBusy}
                    onClick={() => {
                      const next = new Set(selectedModels);
                      for (const m of visibleCatalogModels) {
                        if (next.size >= 100) break;
                        next.add(m);
                      }
                      setSelectedModels([...next]);
                    }}
                  >
                    全选可见
                  </Button>
                  <Button size="sm" variant="ghost" disabled={!selectedModels.length || modelBusy} onClick={() => setSelectedModels([])}>
                    清空
                  </Button>
                </div>
              </div>

              {!catalog.models.length ? (
                <Banner tone="info">没有发现可用模型。请确认已接入有效凭据并重启了托管实例。</Banner>
              ) : (
                <div className="grid max-h-60 gap-1.5 overflow-y-auto rounded-control border border-rule bg-sunken/30 p-2.5 sm:grid-cols-2">
                  {visibleCatalogModels.map((model) => {
                    const checked = selectedModels.includes(model);
                    return (
                      <Checkbox
                        key={model}
                        label={<span className="font-mono text-[12px]">{prefix.trim() + model}</span>}
                        checked={checked}
                        disabled={modelBusy || (selectedModels.length >= 100 && !checked)}
                        onCheckedChange={(on) => setSelectedModels((old) => on ? [...old, model] : old.filter((v) => v !== model))}
                      />
                    );
                  })}
                </div>
              )}

              <div className="flex justify-end gap-2">
                <Button size="sm" variant="secondary" disabled={modelBusy} onClick={() => setCatalog(undefined)}>取消</Button>
                <Button
                  size="sm"
                  variant="primary"
                  loading={modelBusy}
                  disabled={!selectedModels.length || (!catalog.provider && !bindProvider)}
                  onClick={() => void importModels()}
                >
                  导入已选（{selectedModels.length}）
                </Button>
              </div>
            </div>
          )}
        </div>
      </Panel>
    </div>
  );
}
