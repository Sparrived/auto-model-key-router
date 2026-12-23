import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ConfirmProvider } from "@/components/ui/ConfirmProvider";
import { WorkerComponent } from "./worker-component";
import { InstanceWorkerTab } from "../subscriptions/instance-worker-tab";
import SubscriptionsPage from "../subscriptions";

function setup(reply: (action: string) => unknown, onRestart = vi.fn()) {
  const calls: { action: string; body: unknown }[] = [];
  vi.stubGlobal("fetch", async (url: string, options: RequestInit = {}) => {
    const action = url.split("/").at(-1)!;
    calls.push({ action, body: options.body ? JSON.parse(String(options.body)) : null });
    return new Response(JSON.stringify(reply(action)), { status: 200 });
  });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ConfirmProvider>
        <WorkerComponent />
        <InstanceWorkerTab
          instance={{
            id: "demo",
            worker: { state: "running" },
            accounts: [{ name: "local.json", auth_index: 0 }],
          }}
          starting={false}
          restarting={false}
          onStart={vi.fn()}
          onRestart={onRestart}
        />
      </ConfirmProvider>
    </QueryClientProvider>,
  );
  return { calls, onRestart };
}

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

it("发现后仅导入勾选模型，未绑定需明确授权创建供应商", async () => {
  const { calls } = setup((action) => action === "models" ? { models: ["a", "b"], provider: "", config_revision: "r1" } : { imported: 1 });
  fireEvent.click(screen.getByText("扫描可用模型"));
  fireEvent.click(await screen.findByRole("checkbox", { name: "b" }));
  expect(screen.getByText("导入已选（1）").closest("button")).toBeDisabled();
  fireEvent.click(screen.getByRole("checkbox", { name: /同时创建同名供应商 demo/ }));
  fireEvent.click(screen.getByText("导入已选（1）"));
  await waitFor(() => expect(calls.at(-1)).toEqual({
    action: "import",
    body: { config_revision: "r1", models: ["b"], prefix: "", bind_provider: true },
  }));
});

it("诊断展示身份验证与受控事件，不发送启停命令", async () => {
  const calls: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
    const path = new URL(String(input), "http://localhost").pathname;
    calls.push(path);
    if (path === "/api/cpa-accounts") {
      return new Response(JSON.stringify({
        instances: [{ id: "demo", label: "演示托管", worker: { state: "running", pid: 42 }, ok: true, accounts: [] }],
      }), { status: 200 });
    }
    if (path === "/api/cpa-instances/demo/worker/diagnostics") {
      return new Response(JSON.stringify({
        worker: { state: "running", pid: 42 },
        healthy: true,
        events: [{ at: "2026-01-01T00:00:00Z", message: "管理面就绪" }],
      }), { status: 200 });
    }
    return new Response(JSON.stringify({}), { status: 200 });
  });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <ConfirmProvider>
        <SubscriptionsPage />
      </ConfirmProvider>
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByRole("button", { name: "诊断" }));
  expect(await screen.findByText(/身份验证通过/)).toBeVisible();
  expect(screen.getByText(/管理面就绪/)).toBeVisible();
  expect(calls.filter((p) => p.includes("/worker/"))).toEqual(["/api/cpa-instances/demo/worker/diagnostics"]);
});

it("组件繁忙禁止写入，停机后确认才安装，命令不附带路径或版本", async () => {
  let busy = true;
  const { calls } = setup((action) => ({
    platform: "linux/amd64",
    installed: action === "install",
    version: action === "install" ? "v9.1" : undefined,
    busy,
  }));
  fireEvent.click(screen.getByText("运行组件"));
  expect(await screen.findByText("安装稳定版")).toBeDisabled();
  busy = false;
  fireEvent.click(screen.getByText("刷新状态"));
  await waitFor(() => expect(screen.getByText("安装稳定版")).toBeEnabled());
  fireEvent.click(screen.getByText("安装稳定版"));
  const ok = await screen.findByRole("button", { name: "确认安装" });
  expect(calls.some((c) => c.action === "install")).toBe(false);
  fireEvent.click(ok);
  expect(await screen.findByText("v9.1")).toBeVisible();
  expect(calls.at(-1)).toEqual({ action: "install", body: null });
});

it("独立 Worker 与随附版本分开显示；仅确认后发无参安装，历史和隔离状态可查", async () => {
  const channel = "/api/cpa-worker-updates";
  const writes: { path: string; body: BodyInit | null | undefined }[] = [];
  const policy = { mode: "check", interval_minutes: 60, window_start: "", window_end: "", timezone: "UTC", defer_until: "", exclusive_worker: true };
  const status = {
    current: "v8.1.36", host_version: "8.1.1", revision: 2, policy, phase: "available", installable: true,
    candidate: { source: "independent", sdk_version: "v8.1.37", tag: "worker-v8.1.37", asset_version: "1.2.3", protocol: 1, os: "linux", arch: "arm64", asset: "worker", digest: "test" },
    history: [{ at: "2026-12-23T01:00:00Z", phase: "deferred", message: "维护窗口外，等待切换" }],
  };
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    if (init.method === "POST") writes.push({ path: url, body: init.body });
    if (url === "/api/cpa-worker-component") return Response.json({ installed: true, version: "8.0.1", platform: "linux/arm64", busy: true });
    if (url === `${channel}/install`) return Response.json({ ...status, phase: "rolled_back", rollback: "上个版本已恢复", quarantined: "v8.1.37" });
    return Response.json(status);
  });
  render(<QueryClientProvider client={new QueryClient()}><ConfirmProvider><WorkerComponent /></ConfirmProvider></QueryClientProvider>);
  fireEvent.click(screen.getByRole("button", { name: "运行组件" }));
  expect(await screen.findByText("v8.1.36")).toBeVisible();
  expect(screen.getByText("8.1.1")).toBeVisible();
  expect(screen.getByText("8.0.1")).toBeVisible();
  expect(screen.getByText("v8.1.37")).toBeVisible();
  fireEvent.click(screen.getByText(/更新历史/));
  expect(screen.getByText("维护窗口外，等待切换")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "安装独立版本" }));
  const confirm = await screen.findByRole("button", { name: "确认安装" });
  expect(writes).toEqual([]);
  fireEvent.click(confirm);
  expect(await screen.findByText(/上个版本已恢复/)).toBeVisible();
  expect(writes).toEqual([{ path: `${channel}/install`, body: undefined }]);
  expect(screen.getByRole("button", { name: "安装独立版本" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "解除隔离" })).toBeEnabled();
});

it("拒绝非官方地址，仅提交本次回调，轮询完成即移除授权链接并展示内联重启按钮", async () => {
  const url = "https://auth.openai.com/oauth/authorize?state=local";
  let trusted = false;
  const onRestart = vi.fn();
  const { calls } = setup(
    (action) => action === "login"
      ? { state: "local", url: trusted ? url : url.replace(".com", ".com.invalid") }
      : { status: action === "callback" ? "wait" : "ok" },
    onRestart,
  );
  fireEvent.click(screen.getByText("Codex 授权"));
  expect(await screen.findByText(/已阻止打开/)).toBeVisible();
  expect(screen.queryByRole("link")).toBeNull();
  trusted = true;
  fireEvent.click(screen.getByText("Codex 授权"));
  expect(await screen.findByRole("link")).toHaveAttribute("rel", "noopener noreferrer");
  const input = screen.getByLabelText("手动回调地址");
  const submit = screen.getByText("提交回调");
  const valid = "http://localhost:1455/auth/callback?state=local&code=test";
  fireEvent.change(input, { target: { value: valid.replace("=local", "=other") } });
  fireEvent.click(submit);
  await waitFor(() => expect(submit).toBeEnabled());
  expect(calls.filter((c) => c.action === "callback")).toHaveLength(0);
  fireEvent.change(input, { target: { value: valid } });
  fireEvent.click(submit);
  expect(await screen.findByText(/回调已提交/)).toBeVisible();
  expect(input).toHaveValue("");
  expect(calls.at(-1)?.body).toEqual({ provider: "codex", state: "local", url: valid });
  expect(await screen.findByText(/授权成功/, {}, { timeout: 3500 })).toBeVisible();
  expect(screen.queryByRole("link")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "立即重启实例生效" }));
  expect(onRestart).toHaveBeenCalledTimes(1);
});

it("导入不展示凭据内容，删除确认后携带文件名与实际账号索引并提示内联重启", async () => {
  const onRestart = vi.fn();
  const { calls } = setup(() => ({ status: "ok", restart_required: true }), onRestart);
  const credential = { type: "claude", access_token: "not-a-real-key" };
  const file = new File([JSON.stringify(credential)], "demo.json", { type: "application/json" });
  fireEvent.change(screen.getByLabelText("导入凭据"), { target: { files: [file] } });
  fireEvent.click(await screen.findByText("确认导入"));
  expect(await screen.findByText(/凭据已导入/)).toBeVisible();
  expect(screen.getByRole("button", { name: "立即重启实例生效" })).toBeVisible();
  expect(calls.at(-1)).toEqual({ action: "import", body: { name: "demo.json", credential } });
  expect(document.body.textContent).not.toContain(credential.access_token);
  fireEvent.click(screen.getByRole("button", { name: "删除 local.json" }));
  const ok = await screen.findByText("确认删除");
  expect(calls).toHaveLength(1);
  fireEvent.click(ok);
  expect(await screen.findByText(/凭据已删除/)).toBeVisible();
  expect(calls.at(-1)).toEqual({ action: "delete", body: { name: "local.json", auth_index: "0" } });
});
