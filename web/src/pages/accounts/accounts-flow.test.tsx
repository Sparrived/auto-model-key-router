// 账号资源与订阅管理操作流验收：首屏高密度扫描、低频运维进抽屉与分标签工作台。
// 这些用例按真实用户路径点击（筛选、菜单、L3 详情抽屉、SplitView 页签），不直接断言内部状态。

import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Toaster } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ConfirmProvider } from "@/components/ui/ConfirmProvider";
import { SecretProvider } from "@/components/ui/SecretDialog";
import AccountsPage from "./index";
import SubscriptionsPage from "../subscriptions";

const report = {
  fetched_at: "2026-10-24T17:00:00+08:00",
  guard: { enabled: true, interval_seconds: 60, threshold_5h: 0.05, threshold_7d: 0 },
  instances: [
    {
      id: "cpa-main",
      label: "主力 CPA",
      base_url: "http://127.0.0.1:8317",
      ok: true,
      observed_at: "2026-10-24T17:00:00+08:00",
      linked_providers: ["codex-main"],
      accounts: [
        {
          auth_index: "0", name: "codex-main.json", provider: "codex", status: "active",
          account_type: "oauth", project_id: "proj-main",
          success: 90, failed: 10,
          windows: [{ key: "5h", label: "5 小时", remaining: 0.04, reset_at: "2026-10-24T18:00:00+08:00" }],
        },
        { auth_index: "1", name: "claude-team.json", provider: "claude", status: "active", disabled: true },
        { auth_index: "2", name: "gemini-idle.json", provider: "gemini", status: "active", unavailable: true },
        { auth_index: "3", name: "codex-backup.json", provider: "codex", status: "active", windows: [{ key: "5h", label: "5 小时", remaining: 0.5 }] },
      ],
    },
  ],
  subscriptions: [],
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

interface Call { path: string; method: string; body: unknown }

function installFetch(options: { report?: unknown; settings?: unknown; runtimePatchStatus?: number } = {}): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    const method = init?.method ?? "GET";
    let body: unknown = null;
    try { body = init?.body ? JSON.parse(String(init.body)) : null; } catch { body = init?.body; }
    calls.push({ path: url.pathname, method, body });
    if (url.pathname === "/api/cpa-accounts") return json(options.report ?? report);
    if (url.pathname === "/api/settings") return json(options.settings ?? { config_revision: "rev-1", settings: {} });
    if (/^\/api\/cpa-instances\/[^/]+\/accounts\/status$/.test(url.pathname)) {
      return json({ instance: "cpa-main", auth_index: "0", action: "status" });
    }
    if (/^\/api\/cpa-instances\/[^/]+\/accounts\/fields$/.test(url.pathname)) {
      return json({ instance: "cpa-main", auth_index: "0", action: "fields" });
    }
    if (/^\/api\/cpa-instances\/[^/]+\/accounts\/routing-reset$/.test(url.pathname)) {
      return json({ instance: "cpa-main", auth_index: "0", action: "routing-reset" });
    }
    if (/^\/api\/cpa-instances\/[^/]+\/runtime-config$/.test(url.pathname)) {
      if (method === "PATCH" && options.runtimePatchStatus && options.runtimePatchStatus !== 200) {
        return json({ detail: "CPA 配置已被其它操作修改，请重新读取后再保存" }, options.runtimePatchStatus);
      }
      return json({ instance: "cpa-main", etag: "\"v1\"", debug: false, request_retry: 0, strategy: "round-robin", client_api_keys: [] });
    }
    return json({ detail: "not found" }, 404);
  }));
  return calls;
}

function renderPage(client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } }), subscriptions = false) {
  return render(
    <QueryClientProvider client={client}>
      <ConfirmProvider>
        <SecretProvider>
          {subscriptions ? <SubscriptionsPage /> : <AccountsPage />}
          <Toaster />
        </SecretProvider>
      </ConfirmProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => { cleanup(); localStorage.clear(); window.history.replaceState(null, "", "/"); });
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

describe("账号资源页操作流", () => {
  it("首屏只保留可用账号、额度告警、冻结 Key 三项指标", async () => {
    installFetch();
    renderPage();

    expect(await screen.findByText("可用账号")).toBeInTheDocument();
    expect(screen.getByText("额度告警")).toBeInTheDocument();
    expect(screen.getByText("冻结 Key")).toBeInTheDocument();
    const strip = screen.getByText("可用账号").parentElement?.parentElement as HTMLElement;
    expect(within(strip).queryByText("额度冻结")).not.toBeInTheDocument();
    expect(screen.queryByText("调度总量")).not.toBeInTheDocument();
    expect(screen.getByText(/1 个实例 · 0 条订阅/)).toBeInTheDocument();
  });

  it("「需处理」把停用、冷却与低额度账号合并成一个筛选", async () => {
    const user = userEvent.setup();
    installFetch();
    renderPage();

    expect(await screen.findByText(/显示 4 \/ 4 个账号/)).toBeInTheDocument();
    await user.click(screen.getByRole("radio", { name: /需处理/ }));
    await waitFor(() => expect(screen.getByText(/显示 3 \/ 4 个账号/)).toBeInTheDocument());
    expect(screen.queryByText("codex-backup.json")).not.toBeInTheDocument();

    await user.click(screen.getByRole("radio", { name: /可用/ }));
    await waitFor(() => expect(screen.getByText(/显示 2 \/ 4 个账号/)).toBeInTheDocument());
    expect(screen.getByText("codex-backup.json")).toBeInTheDocument();
    expect(screen.getByText("codex-main.json")).toBeInTheDocument();
    expect(screen.queryByText("claude-team.json")).not.toBeInTheDocument();
  });

  it("订阅管理配置页签内可打开实例配置与冻结规则", async () => {
    const user = userEvent.setup();
    installFetch();
    renderPage(undefined, true);

    expect(await screen.findByRole("heading", { name: "主力 CPA" })).toBeInTheDocument();
    await user.click(screen.getByRole("tab", { name: "配置与策略" }));
    expect(await screen.findByRole("button", { name: "编辑冻结规则" })).toBeInTheDocument();

    await user.click(screen.getAllByRole("button", { name: "实例配置" })[0]);
    expect(await screen.findByRole("dialog", { name: "主力 CPA · 实例配置" })).toBeInTheDocument();
  });

  it("账号菜单里编辑配置，停用账号仍需危险确认", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();

    expect(await screen.findByText("codex-backup.json")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "codex-backup.json 的账号操作" }));
    await user.click(await screen.findByRole("menuitem", { name: "账号配置" }));
    const configSheet = await screen.findByRole("dialog", { name: "codex-backup.json · 账号配置" });
    expect(within(configSheet).getByLabelText("显示名称")).toBeInTheDocument();
    await user.click(within(configSheet).getByRole("button", { name: "取消" }));

    await user.click(screen.getByRole("button", { name: "codex-backup.json 的账号操作" }));
    await user.click(await screen.findByRole("menuitem", { name: "停用账号" }));
    const confirmDialog = await screen.findByRole("dialog");
    expect(within(confirmDialog).getByText(/该账号会立即退出 CPA 自己的候选池/)).toBeInTheDocument();
    await user.click(within(confirmDialog).getByRole("button", { name: "停用账号" }));

    await waitFor(() => expect(
      calls.filter((call) => call.method === "PATCH" && call.path === "/api/cpa-instances/cpa-main/accounts/status"),
    ).toHaveLength(1));
    const patch = calls.find((call) => call.method === "PATCH" && call.path === "/api/cpa-instances/cpa-main/accounts/status");
    expect(patch?.body).toMatchObject({ auth_index: "3", name: "codex-backup.json", disabled: true });
  });

  it("诊断信息不占主屏，点击账号行在 L3 详情抽屉「运维与诊断」中展示", async () => {
    const user = userEvent.setup();
    installFetch();
    renderPage();

    expect(await screen.findByText("codex-main.json")).toBeInTheDocument();
    // 授权类型、项目 ID 等诊断明细不再污染主表格。
    expect(screen.queryByText("proj-main")).not.toBeInTheDocument();

    await user.click(screen.getByText("codex-main.json"));
    const sheet = await screen.findByRole("dialog", { name: /codex-main\.json/ });
    await user.click(within(sheet).getByRole("tab", { name: "运维与诊断" }));

    expect(await within(sheet).findByText("proj-main")).toBeInTheDocument();
    expect(within(sheet).getByText("oauth")).toBeInTheDocument();
    expect(within(sheet).getByText("100 次")).toBeInTheDocument();
  });

  it("订阅管理配置页签展示端点与关联供应商", async () => {
    const user = userEvent.setup();
    installFetch();
    renderPage(undefined, true);

    expect(await screen.findByRole("heading", { name: "主力 CPA" })).toBeInTheDocument();
    await user.click(screen.getByRole("tab", { name: "配置与策略" }));
    expect(await screen.findByText("关联供应商")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "codex-main" })).toBeInTheDocument();
  });

  it("清除冷却先确认，再按 auth_index 发路由重置", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();

    expect(await screen.findByText("codex-backup.json")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "codex-backup.json 的账号操作" }));
    await user.click(await screen.findByRole("menuitem", { name: "清除冷却" }));

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/不会解除 AMKR 额度冻结/)).toBeInTheDocument();
    expect(within(dialog).getByText(/不会恢复上游真实额度/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "清除冷却状态" }));

    await waitFor(() => expect(
      calls.filter((call) => call.method === "POST" && call.path === "/api/cpa-instances/cpa-main/accounts/routing-reset"),
    ).toHaveLength(1));
    const reset = calls.find((call) => call.method === "POST" && call.path === "/api/cpa-instances/cpa-main/accounts/routing-reset");
    expect(reset?.body).toEqual({ auth_index: "3" });
  });

  it("账号配置只提交改动过的显示名称", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();

    expect(await screen.findByText("codex-backup.json")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "codex-backup.json 的账号操作" }));
    await user.click(await screen.findByRole("menuitem", { name: "账号配置" }));
    const sheet = await screen.findByRole("dialog", { name: "codex-backup.json · 账号配置" });
    await user.type(within(sheet).getByLabelText("显示名称"), "备用账号");
    await user.click(within(sheet).getByRole("button", { name: "保存到 CPA" }));

    await waitFor(() => expect(
      calls.filter((call) => call.method === "PATCH" && call.path === "/api/cpa-instances/cpa-main/accounts/fields"),
    ).toHaveLength(1));
    const patch = calls.find((call) => call.method === "PATCH" && call.path === "/api/cpa-instances/cpa-main/accounts/fields");
    expect(patch?.body).toMatchObject({ auth_index: "3", name: "codex-backup.json", label: "备用账号" });
    expect(patch?.body).not.toHaveProperty("note");
  });

  it("实例配置冲突时保留草稿并锁住再次保存", async () => {
    const user = userEvent.setup();
    installFetch({ runtimePatchStatus: 409 });
    renderPage(undefined, true);

    expect(await screen.findByRole("heading", { name: "主力 CPA" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "实例配置" }));
    const sheet = await screen.findByRole("dialog", { name: "主力 CPA · 实例配置" });

    await user.selectOptions(within(sheet).getByLabelText("账号路由策略"), "fill-first");
    await user.click(within(sheet).getByRole("button", { name: "保存到 CPA" }));

    expect(await within(sheet).findByText(/配置已被其它操作更新/)).toBeInTheDocument();
    expect(within(sheet).getByLabelText("账号路由策略")).toHaveValue("fill-first");
    expect(within(sheet).queryByRole("button", { name: "保存到 CPA" })).not.toBeInTheDocument();
  });
});
