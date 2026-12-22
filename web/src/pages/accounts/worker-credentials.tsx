import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { Dialog } from "@/components/ui/Dialog";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { ApiError, request } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import type { CPAAccount } from "@/lib/types";

type Props = { id: string; accounts: CPAAccount[] };
type Provider = "claude" | "codex";
type Session = { provider: Provider; state: string; url: string };
type Result = { status: "wait" | "ok" | "error"; restart_required?: boolean };

function post<T>(id: string, action: string, body: unknown) {
  return request<T>(`/api/cpa-instances/${encodeURIComponent(id)}/credentials/${action}`, {
    method: "POST", body, cache: "no-store",
  });
}

// 仅允许用户主动打开厂商授权页。不要把后端任意 URL 当作可信跳转。
function safeLogin({ url, state, provider }: Session) {
  try {
    const u = new URL(url);
    const valid = provider === "claude" ? u.origin === "https://claude.ai" && u.pathname === "/oauth/authorize"
      : u.origin === "https://auth.openai.com" && u.pathname === "/oauth/authorize";
    return valid && !u.username && !u.password && !!state && u.searchParams.getAll("state").length === 1 && u.searchParams.get("state") === state;
  } catch { return false; }
}

// 错误正文有可能包含回调码或上传内容，仅显示固定提示。
function failure(cause: unknown) {
  if (cause instanceof ApiError) {
    if ([401, 403, 404].includes(cause.status)) return "请从本机直连并检查主密钥、运维开关及 Worker 状态。";
    if (cause.status === 409) return "凭据已存在或状态已变化，请检查文件名、刷新账号列表或重新授权。";
    if (cause.status === 422) return "输入格式不受支持，请检查回调地址或标准 CPA 凭据文件。";
  }
  return "操作未完成，请检查 Worker 状态与输入后重试。";
}

export function WorkerCredentials(props: Props) {
  const [open, setOpen] = useState(false);
  return <>
    <Button size="sm" onClick={() => setOpen(true)}>管理凭据</Button>
    {open && <CredentialDialog key={props.id} {...props} close={() => setOpen(false)} />}
  </>;
}

function CredentialDialog({ id, accounts, close }: Props & { close: () => void }) {
  const client = useQueryClient();
  const confirm = useConfirm();
  const callback = useRef<HTMLInputElement>(null);
  const [session, setSession] = useState<Session>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");

  useEffect(() => {
    if (!session || busy) return;
    let closed = false;
    let timer: ReturnType<typeof setTimeout>;
    let attempts = 0;
    const poll = async () => {
      try {
        const result = await post<Result>(id, "status", { state: session.state });
        if (closed) return;
        if (result.status === "wait" && ++attempts < 150) {
          timer = setTimeout(poll, 2000);
          return;
        }
        setSession(undefined);
        setNotice("");
        if (result.status !== "ok") {
          setError("授权失败或等待超时，请重新发起登录。");
          return;
        }
        setError("");
        setNotice("授权成功。若账号尚未出现，请重启此 Worker。");
        void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
      } catch (cause) {
        if (closed) return;
        setSession(undefined);
        setNotice("");
        setError(failure(cause));
      }
    };
    timer = setTimeout(poll, 2000);
    return () => { closed = true; clearTimeout(timer); };
  }, [session, id, client, busy]);

  async function perform(task: () => Promise<void>) {
    if (busy) return;
    setBusy(true);
    setNotice("");
    setError("");
    try { await task(); } catch (cause) { setError(failure(cause)); } finally { setBusy(false); }
  }

  function login(provider: Provider) {
    return perform(async () => {
      const { url, state } = await post<Session>(id, "login", { provider });
      const next = { url, state, provider };
      if (!safeLogin(next)) return setError("授权地址或会话校验失败，已阻止打开。");
      setSession(next);
    });
  }

  function submitCallback() {
    if (!session || !callback.current) return;
    const url = callback.current.value.trim();
    callback.current.value = "";
    return perform(async () => {
      const { provider, state } = session;
      let u: URL;
      try { u = new URL(url); } catch { return setError("请粘贴本次授权返回的完整本机回调地址。"); }
      const expected = provider === "claude" ? "http://localhost:54545/callback" : "http://localhost:1455/auth/callback";
      if (u.origin + u.pathname !== expected || u.username || u.password
        || u.searchParams.getAll("state").length !== 1 || u.searchParams.get("state") !== state || u.searchParams.getAll("code").length !== 1 || !u.searchParams.get("code")) {
        return setError("请粘贴本次授权返回的完整本机回调地址。");
      }
      const result = await post<Result>(id, "callback", { provider, state, url });
      if (result.status === "wait") setNotice("回调已提交，等待授权结果。");
      else setError("回调未被接受，请重试。");
    });
  }

  function change(action: "import" | "delete", name: string, file?: File, authIndex?: string) {
    return perform(async () => {
      if (file && (!file.size || file.size > 128 * 1024)) return setError("请选择单个非空 JSON 凭据文件，最大 128 KiB。");
      if (file && (!/^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,174}\.json$/.test(name) || name.includes("..")
        || /^(con|prn|aux|nul|com[1-9]|lpt[1-9])\./i.test(name))) return setError("请使用以字母或数字开头的安全 .json 文件名。");
      const verb = action === "import" ? "导入" : "删除";
      if (!await confirm({ title: `${verb}本机凭据？`, danger: true, confirmLabel: `确认${verb}`,
        message: file ? `将 ${name} 发送给本机实例 ${id}。请确认文件来源可信。`
          : `从 ${id} 删除 ${name}，此操作无法撤销。请先备份并确认账号。` })) return;
      let credential: unknown;
      if (file) {
        try { credential = JSON.parse(await file.text()); } catch { return setError("无法读取 JSON 文件。"); }
        if (!credential || typeof credential !== "object" || Array.isArray(credential) || !("type" in credential)
          || (credential.type !== "claude" && credential.type !== "codex") || !("access_token" in credential)
          || typeof credential.access_token !== "string" || !credential.access_token.trim()) return setError("仅支持单个含 access_token 的 Claude 或 Codex 凭据对象。");
      }
      const result = await post<Result>(id, action, file ? { name, credential } : { name, auth_index: authIndex });
      if (result.status !== "ok") return setError("凭据变更未完成。");
      setNotice(`凭据已${verb}，请重启此 Worker 以重新加载账号。`);
      void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
    });
  }

  return <Dialog open title={`管理凭据 · ${id}`} description="仅本机直连运维可用。不要分享授权链接、回调地址或凭据文件。"
    preventClose={busy} hideClose={busy} onOpenChange={(next) => { if (!next && !busy) close(); }}>
    <div className="space-y-4 text-body text-ink-2">
      {error && <Banner tone="critical">{error}</Banner>}
      {notice && <Banner tone="info">{notice}</Banner>}
      {session ? <div className="space-y-3">
        <a className="text-accent underline" href={session.url} target="_blank" rel="noopener noreferrer" referrerPolicy="no-referrer">
          打开 {session.provider === "claude" ? "Claude" : "Codex"} 官方授权页 ↗
        </a>
        <p className="text-meta text-ink-3">正在等待授权。若浏览器未自动返回，可在此手动提交回调地址。</p>
        <Field label="回调地址"><Input type="password" autoComplete="off" disabled={busy} ref={callback} /></Field>
        <div className="flex gap-2">
          <Button disabled={busy} size="sm" onClick={() => void submitCallback()}>提交回调</Button>
          <Button disabled={busy} size="sm" variant="ghost" onClick={() => { setSession(undefined); setError(""); setNotice(""); }}>停止等待</Button>
        </div>
      </div> : <>
        <div className="flex gap-2">
          <Button size="sm" disabled={busy} onClick={() => void login("claude")}>Claude 授权</Button>
          <Button size="sm" disabled={busy} onClick={() => void login("codex")}>Codex 授权</Button>
        </div>
        <Field label="导入凭据" hint="单个 Claude 或 Codex 标准 JSON 凭据，最大 128 KiB。导入或删除后需重启 Worker。">
          <input type="file" className="text-meta" disabled={busy} accept=".json,application/json" onChange={(event) => {
            const file = event.target.files?.[0];
            event.target.value = "";
            if (file) void change("import", file.name, file);
          }} />
        </Field>
        {!!accounts.length && <div className="divide-y divide-rule border-t border-rule">
          {accounts.map((account, i) => {
            const name = account.name ?? "";
            const auth = String(account.auth_index ?? "");
            return <div key={`${auth}-${i}`} className="flex items-center justify-between gap-2 py-1.5">
              <span className="min-w-0 break-all text-meta">{name || "未命名凭据"}</span>
              <Button size="sm" variant="danger-ghost" disabled={busy || !name || !auth} aria-label={`删除 ${name}`}
                onClick={() => void change("delete", name, undefined, auth)}>删除</Button>
            </div>;
          })}
        </div>}
      </>}
    </div>
  </Dialog>;
}
