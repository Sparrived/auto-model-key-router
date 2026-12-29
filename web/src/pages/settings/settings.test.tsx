// 设置页验收：运行设置只提交改动字段；固定底栏报告脏项；重置本地 Key 会更新本机凭据。

import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ConfirmProvider } from "@/components/ui/ConfirmProvider";
import { SecretProvider } from "@/components/ui/SecretDialog";
import { defaultRedaction } from "@/lib/credential-redaction";
import SettingsPage from "./index";

interface Call { path: string; method: string; body: unknown }

const SETTINGS = {
  credential_redaction: defaultRedaction(),
  host: "127.0.0.1",
  port: 8000,
  request_timeout: 120,
  stream_first_byte_timeout: 60,
  stream_idle_timeout: 300,
  max_retries: 2,
  local_auth_enabled: true,
  local_api_key_fingerprint: "ab12cd34",
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

function installFetch(automation?: (call: Call) => Response, settings: typeof SETTINGS = SETTINGS): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    const method = init?.method ?? "GET";
    let body: unknown = null;
    try { body = init?.body ? JSON.parse(String(init.body)) : null; } catch { body = init?.body; }
    calls.push({ path: url.pathname, method, body });
    if (automation && url.pathname.startsWith("/ui/update/automation")) return automation({ path: url.pathname, method, body });
    if (url.pathname === "/api/workspaces") return json({ workspaces: [] });
    if (url.pathname === "/api/settings/credential-redaction/preview") {
      return json({ text: "{{AMKR_demo}}", counts: { password: 1 }, action: "mask" });
    }
    if (url.pathname === "/api/settings" && method === "GET") return json({ config_revision: "rev-1", settings });
    if (url.pathname === "/api/settings" && method === "PUT") {
      return json({ config_revision: "rev-2", settings: { ...settings, ...(body as object) } });
    }
    if (url.pathname === "/api/settings/local-api-key") {
      return json({ config_revision: "rev-3", local_api_key: "new-secret", local_api_key_fingerprint: "ff00", settings: { ...SETTINGS, local_api_key_fingerprint: "ff00" } });
    }
    if (url.pathname === "/api/tool") return json({ version: "1.0.0", latest_version: "1.0.0", webui_available: true, webui_enabled: true, webui_mounted: true });
    if (url.pathname === "/ui/update/status") return json({ supported: true, available: true, current_version: "1.0.0" });
    if (url.pathname === "/api/update/check") return json({ update_available: true, latest_version: "2.0.0" });
    if (url.pathname === "/ui/update/apply") return json({ message: "重启中" });
    if (url.pathname === "/health") return json({ status: "ok", version: "1.0.0" });
    if (url.pathname === "/metrics") return json({ window: { hours: 1 }, total: { requests: 12 }, started_at: "2026-10-24T10:00:00+08:00", database_path: "C:/tmp/amkr.db", count_semantics: "每个请求记一次" });
    return json({ detail: "not found" }, 404);
  }));
  return calls;
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <ConfirmProvider><SecretProvider><SettingsPage /></SecretProvider></ConfirmProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  cleanup();
  localStorage.clear();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("设置页", () => {
  it("原生主程序保留手动跨版本入口，自动更新仅限补丁", async () => {
    const user = userEvent.setup();
    const calls = installFetch(() => json({
      current: "1.0.0", host_version: "1.0.0", latest: "2.0.0", installed: { source: "native" }, installable: false,
      phase: "current", revision: 1, policy: { mode: "patch", timezone: "UTC", interval_minutes: 10 },
    }));
    renderPage();
    await user.click(await screen.findByRole("button", { name: "检查最新稳定版" }));
    await user.click(await screen.findByRole("button", { name: "立即更新至 2.0.0" }));
    expect(calls.filter(c => c.path === "/ui/update/apply")).toHaveLength(0);
    await user.click(await screen.findByRole("button", { name: "更新并重启" }));
    expect(calls.filter(c => c.path === "/ui/update/apply")).toEqual([{ path: "/ui/update/apply", method: "POST", body: null }]);
  });

  it("检查命令仅提交一次，异步完成后展示新状态；没有管理员权限时不降级为旧的执行入口", async () => {
    const user = userEvent.setup();
    let checked = false;
    const status = { current: "1.0.0", host_version: "1.0.0", installable: true, phase: "idle", revision: 1,
      policy: { mode: "off", timezone: "UTC", interval_minutes: 10 } };
    const calls = installFetch(({ method }) => {
      if (method === "POST") { checked = true; return json(status, 202); }
      return checked ? json({ detail: "forbidden" }, 403) : json(status);
    });
    renderPage();
    await user.click(await screen.findByRole("button", { name: "检查更新" }));
    expect(await screen.findByText(/没有更新权限/, {}, { timeout: 3000 })).toBeVisible();
    expect(screen.queryByRole("button", { name: "检查更新" })).toBeNull();
    expect(calls.filter(c => c.method === "POST")).toHaveLength(1);
  });

  it("主程序策略独立保存，提交修订号和跨夜窗口，受限环境只检查而不安装", async () => {
    const user = userEvent.setup();
    const base = { mode: "off", interval_minutes: 120, window_start: "23:00", window_end: "01:30", timezone: "Asia/Shanghai", defer_until: "", locked: false };
    const status = { current: "1.0.0", host_version: "1.0.0", policy: base, revision: 10, phase: "idle", installable: false, disabled_reason: "当前部署由 Compose 管理" };
    const calls = installFetch(({ method, body }) => json(method === "PUT" ? { ...status, ...(body as object), revision: 11 } : status));
    renderPage();
    const mode = await screen.findByRole("combobox", { name: "自动策略" });
    expect(screen.getByText(/当前部署由 Compose 管理/)).toBeVisible();
    expect(screen.queryByRole("button", { name: "立即更新" })).not.toBeInTheDocument();
    await user.selectOptions(mode, "check");
    const save = screen.getByRole("button", { name: "保存策略" });
    await user.click(save);
    await waitFor(() => expect(calls.filter(c => c.method === "PUT")).toEqual([
      { path: "/ui/update/automation", method: "PUT", body: { policy: { ...base, mode: "check" }, revision: 10 } },
    ]));
    await waitFor(() => expect(save).toBeDisabled());
    await user.click(screen.getByRole("button", { name: "检查更新" }));
    expect(calls.filter(c => c.method === "POST")).toEqual([{ path: "/ui/update/automation/check", method: "POST", body: null }]);
  });

  it("以未保存的脱敏策略预览，关闭清空样本，保存只提交策略", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();
    await user.click(await screen.findByRole("switch", { name: "凭据脱敏" }));
    await user.click(screen.getByRole("button", { name: "脱敏预览" }));
    const sample = await screen.findByPlaceholderText(/DATABASE_PASSWORD/);
    await user.type(sample, "demo-secret");
    await user.click(screen.getByRole("button", { name: "检查文本" }));
    expect(await screen.findByLabelText("遮蔽结果")).toHaveValue("{{AMKR_demo}}");
    expect(calls.find((c) => c.path.endsWith("/preview"))?.body).toMatchObject({
      text: "demo-secret", credential_redaction: { enabled: true, action: "mask" },
    });
    expect(calls.some((c) => c.method === "PUT")).toBe(false);
    await user.click(screen.getByRole("button", { name: "关闭并清空" }));
    await user.click(screen.getByRole("button", { name: "脱敏预览" }));
    expect(await screen.findByPlaceholderText(/DATABASE_PASSWORD/)).toHaveValue("");
    await user.click(screen.getByRole("button", { name: "关闭并清空" }));
    await user.click(screen.getByRole("button", { name: "保存运行设置" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
      config_revision: "rev-1", credential_redaction: { ...defaultRedaction(), enabled: true },
    }));
  });

  it("旧数据的还原字段被忽略：不提供还原选项、不算改动、保存不再提交", async () => {
    const user = userEvent.setup();
    const legacy = { ...defaultRedaction(), restore: true, restore_mode: "full" };
    const calls = installFetch(undefined, { ...SETTINGS, credential_redaction: legacy });
    renderPage();
    await user.click(await screen.findByRole("button", { name: "配置策略" }));
    expect(screen.queryByRole("combobox", { name: "还原方式" })).toBeNull();
    expect(screen.queryByText(/未保存的更改/)).toBeNull();
    await user.click(screen.getByRole("switch", { name: "凭据脱敏" }));
    expect(screen.getByText(/自动还原/)).toBeVisible();
    await user.click(screen.getByRole("button", { name: "保存运行设置" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
      config_revision: "rev-1", credential_redaction: { ...defaultRedaction(), enabled: true },
    }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("只提交发生变化的运行设置，并在固定底栏显示脏项数", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();
    const port = await screen.findByRole("spinbutton", { name: /端口/ });
    expect(port).toHaveValue(8000);
    await user.clear(port);
    await user.type(port, "9000");
    expect(screen.getByText("有 1 项未保存的更改")).toBeInTheDocument();
    const bar = screen.getByRole("status");
    await user.click(within(bar).getByRole("button", { name: "保存运行设置" }));
    await waitFor(() => {
      const put = calls.find((call) => call.path === "/api/settings" && call.method === "PUT");
      expect(put).toBeTruthy();
      expect(put?.body).toMatchObject({ port: 9000 });
      expect(put?.body).not.toHaveProperty("host");
      expect(put?.body).not.toHaveProperty("request_timeout");
    });
    await waitFor(() => expect(screen.queryByText("有 1 项未保存的更改")).not.toBeInTheDocument());
  });

  it("重置本地鉴权 Key 前要求确认，成功后同步更新 localStorage", async () => {
    const user = userEvent.setup();
    installFetch();
    localStorage.setItem("amkr.apiKey", "old-secret");
    renderPage();
    expect(await screen.findByText("ab12cd34")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "重置本地鉴权 Key" }));
    const confirmDialog = await screen.findByRole("dialog");
    expect(within(confirmDialog).getByText(/现有客户端需要改用新 Key/)).toBeInTheDocument();
    await user.click(within(confirmDialog).getByRole("button", { name: "重置" }));
    await waitFor(() => expect(localStorage.getItem("amkr.apiKey")).toBe("new-secret"));
    expect(await screen.findByText("新的本地鉴权 Key")).toBeInTheDocument();
    expect(localStorage.getItem("amkr.apiKey")).toBe("new-secret");
  });
});
