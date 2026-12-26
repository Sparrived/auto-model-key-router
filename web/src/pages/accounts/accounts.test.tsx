// 账号资源与订阅管理验收：额度口径、故障隔离、刷新请求数、重置卡按需读取与危险确认、
// 额度冻结的展示与全来源解冻、SplitView 订阅目录与托管上线检查清单。

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Toaster } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ConfirmProvider } from "@/components/ui/ConfirmProvider";
import { SecretProvider } from "@/components/ui/SecretDialog";
import { formatDateTime } from "@/lib/format";
import { currentIndex } from "@/lib/pricing";
import { summarizeUsage } from "./usage-panel";
import { windowCost } from "./quota-forecast";
import { queryKeys } from "@/lib/query-keys";
import AccountsPage from "./index";
import SubscriptionsPage from "../subscriptions";

interface Call {
  path: string;
  method: string;
  body: unknown;
}

const report = {
  fetched_at: "2026-10-24T17:00:00+08:00",
  instances: [
    {
      id: "cpa-main",
      label: "主力 CPA",
      base_url: "http://127.0.0.1:8317",
      ok: true,
      observed_at: "2026-10-24T17:00:00+08:00",
      accounts: [
        {
          auth_index: "0",
          name: "codex-main.json",
          email: "main@example.com",
          provider: "codex",
          status: "active",
          account_type: "oauth",
          project_id: "aicode-consumers",
          supports_quota: true,
          success: 90,
          failed: 10,
          windows: [{ key: "5h", label: "5 小时", remaining: 0.04, reset_at: "2026-10-24T18:00:00+08:00" }],
          recent_requests: [{ time: "17:00", success: 2, failed: 0 }, { time: "16:50", success: 0, failed: 0 }],
        },
        {
          auth_index: "1",
          name: "claude-team.json",
          provider: "claude",
          status: "active",
          supports_quota: true,
          success: 18,
          failed: 2,
          windows: [{ key: "weekly", label: "每周", remaining: 0.15 }],
          recent_requests: [{ time: "17:00", success: 1, failed: 0 }],
        },
      ],
    },
    {
      id: "cpa-broken",
      label: "备用 CPA",
      base_url: "http://127.0.0.1:8318",
      ok: false,
      error: "无法连接 CPA: connection refused",
      accounts: [],
    },
  ],
  subscriptions: [
    {
      id: "sub-1",
      kind: "opencode_go",
      vendor: "OpenCode Go",
      provider_id: "opencode",
      key_name: "team",
      base_url: "https://opencode.ai",
      ok: true,
      windows: [{ key: "monthly", label: "本月", remaining: 0.5 }],
    },
  ],
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

function renderPage(client: QueryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } }), subscriptions = false) {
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

function installFetch(options: {
  instances?: unknown;
  canCreateWorker?: boolean;
  resetStatus?: number;
  useStatus?: number;
  useOutcome?: string;
  report?: unknown;
  reports?: unknown[];
  settings?: unknown;
  providers?: unknown;
} = {}): Call[] {
  const calls: Call[] = [];
  let accountReads = 0;
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    const method = init?.method ?? "GET";
    let body: unknown = null;
    try { body = init?.body ? JSON.parse(String(init.body)) : null; } catch { body = init?.body; }
    calls.push({ path: url.pathname, method, body });
    if (url.pathname === "/ui/pricing.json") {
      return json({
        models: {
          a: { input: 2, output: 8, cache_read: 1, cache_write: 4 },
          b: { input: 1, output: 5 },
        },
      });
    }
    if (url.pathname === "/api/cpa-accounts") {
      const queue = options.reports;
      const current = queue ? queue[Math.min(accountReads, queue.length - 1)] : options.report ?? report;
      accountReads += 1;
      return json(current);
    }
    if (url.pathname === "/api/providers" && method === "GET") {
      return json(options.providers ?? { config_revision: "rev-p1", providers: [] });
    }
    if (url.pathname.startsWith("/api/quota-freezes/") && method === "DELETE") {
      const [, , , providerId, keyName] = url.pathname.split("/");
      return json({
        released: true,
        provider_id: decodeURIComponent(providerId),
        key_name: decodeURIComponent(keyName),
        suppressed_until: "2026-10-24T18:10:00+08:00",
      });
    }
    if (url.pathname === "/api/cpa-reset-credits") {
      if (options.resetStatus && options.resetStatus !== 200) return json({ detail: "没有这个能力" }, options.resetStatus);
      return json({
        fetched_at: "2026-10-24T17:00:00+08:00",
        instances: [{
          id: "cpa-main",
          label: "主力 CPA",
          ok: true,
          accounts: [
            { auth_index: "0", provider: "codex", reset_credits: { provider: "codex", available_count: 2, redeemable_count: 2, eligible: true, credits: [{ id: "c1", expires_at: "2026-10-25T00:00:00Z", usable: true }] } },
            { auth_index: "1", provider: "claude", reset_credits: { provider: "claude", available_count: 1, redeemable_count: 1, eligible: true, credits: [] } },
          ],
        }],
      });
    }
    if (url.pathname === "/api/cpa-reset-credits/use") {
      if (options.useStatus && options.useStatus !== 200) return json({ detail: "消耗失败" }, options.useStatus);
      return json({ instance: "cpa-main", auth_index: "0", outcome: options.useOutcome ?? "reset" });
    }
    if (url.pathname === "/api/cpa-instances/cpa-main/accounts/quota-recheck") {
      return json({ quota: "available", released: 1, routing: "manual" });
    }
    if (url.pathname === "/api/cpa-instances") return json({ config_revision: "rev-1", instances: options.instances ?? {}, can_create_worker: options.canCreateWorker });
    if (url.pathname === "/api/cpa-workers" && method === "POST") return json({ id: "demo-1", base_url: "http://127.0.0.1:18317", worker: { state: "stopped" } });
    if (/^\/api\/providers\/[^/]+\/keys\/[^/]+$/.test(url.pathname) && method === "PUT") return json({ enabled: true });
    if (url.pathname === "/api/cpa-instances/cpa-broken/worker/start" && method === "POST") return json({ state: "running", pid: 8317 });
    if (url.pathname === "/api/cpa-instances/cpa-main/accounts/fields" && method === "PATCH") return json({ action: "fields" });
    if (url.pathname === "/api/settings" && options.settings !== undefined) return json(options.settings);
    return json({ detail: "not found" }, 404);
  }));
  return calls;
}

beforeEach(() => {
  cleanup();
  localStorage.clear();
  window.history.replaceState(null, "", "/");
});

afterEach(() => {
  cleanup();
  window.history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
});

describe("账号资源与订阅管理", () => {
  it("账号按已知金额计下限，但部分计价不能反推订阅价值", () => {
    const billing = { input: 1, output: 2, cache_read: 0, cache_write: 0, requests: 2, priced_requests: 1, priced_tokens: 12, partial: true };
    const row = { upstream_model_id: "sunburst", prompt_tokens: 15, completion_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, billing };
    const usage = [row];
    const summary = summarizeUsage([{ usage, requests: 2, failed: 0 }], null);
    expect(summary.display).toBe("≥ $3.00");
    expect(summary.priced).toBe(1);
    expect(windowCost(null, { status: "estimated", drop: 0.2, usage })).toBeNull();
    expect(windowCost(null, { status: "estimated", drop: 0.2, usage: [{ ...row, billing: { ...billing, partial: false, priced_requests: 2 } }] })).toBe(15);
  });

  it("三种来源共用筛选，普通 Key 只提交启停与版本，不取管理清单，且支持列表/卡片视图切换", async () => {
    const user = userEvent.setup();
    const calls = installFetch({
      report: {
        ...report,
        config_revision: "rev-key",
        provider_keys: [
          { provider_id: "plain", key_name: "backup", enabled: false, models: ["image-local"] },
        ],
      },
    });
    renderPage();
    expect(await screen.findByText("显示 4 / 4 个账号")).toBeVisible();
    expect(screen.queryByText("添加 CPA 实例")).toBeNull();

    // 默认高密度列表；切到卡片视图时普通供应商 Key 独立收在底部紧凑分节。
    await user.click(screen.getByRole("radio", { name: "卡片" }));
    expect(screen.getByText("普通供应商 Key（1）")).toBeVisible();
    await user.click(screen.getByRole("radio", { name: "列表" }));

    const search = screen.getByLabelText("搜索账号、邮箱、供应商或项目");
    await user.type(search, "image-local");
    expect(screen.getByText("显示 1 / 4 个账号")).toBeVisible();
    expect(screen.queryByText("OpenCode Go")).toBeNull();

    await user.click(screen.getByRole("button", { name: "启用" }));
    await user.click(await screen.findByText("确认启用"));
    await waitFor(() => expect(calls.filter((c) => c.method === "PUT")).toEqual([
      { path: "/api/providers/plain/keys/backup", method: "PUT", body: { enabled: true, config_revision: "rev-key" } },
    ]));

    await user.clear(search);
    await user.click(screen.getByRole("radio", { name: /直接订阅/ }));
    expect(screen.getByText("OpenCode Go")).toBeVisible();
    expect(screen.queryByText("backup")).toBeNull();
    expect(calls.some((c) => ["/api/providers", "/api/cpa-instances"].includes(c.path))).toBe(false);
  });

  it("订阅管理左栏统一收纳 CPA 实例与自动发现的直接订阅，账号支持定位到账号资源页并清除范围", async () => {
    const user = userEvent.setup();
    installFetch();
    renderPage(undefined, true);

    expect(await screen.findByRole("heading", { name: "主力 CPA" })).toBeVisible();
    // 直接订阅也纳入订阅管理左栏，点击可切至直接订阅详情。
    await user.click(screen.getByRole("button", { name: /OpenCode Go/ }));
    expect(await screen.findByText("直接订阅 · 自动发现")).toBeVisible();

    // 切回主力 CPA，点索引为 0 的账号打开 L3 详情抽屉并支持定位。
    await user.click(screen.getByRole("button", { name: /主力 CPA/ }));
    await user.click(await screen.findByText("codex-main.json"));
    const sheet = await screen.findByRole("dialog", { name: /codex-main\.json/ });
    await user.click(within(sheet).getByRole("button", { name: "在账号资源页定位" }));
    expect(window.location.hash).toBe("#/accounts?instance=cpa-main&account=0");

    cleanup();
    renderPage();
    expect(await screen.findByText("codex-main.json")).toBeVisible();
    expect(screen.queryByText("claude-team.json")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /实例：cpa-main/ }));
    expect(await screen.findByText("claude-team.json")).toBeVisible();
  });

  it("托管实例通过统一「添加 CPA 实例」抽屉单独创建，不发整表、密钥或启动指令，创建后自动选中", async () => {
    const user = userEvent.setup();
    const worker = { id: "demo-1", label: "演示实例", base_url: "http://127.0.0.1:18317", worker: { state: "stopped" }, ok: false, accounts: [] };
    const calls = installFetch({
      canCreateWorker: true,
      instances: { other: { management_key: "external" } },
      reports: [report, { ...report, instances: [worker] }],
    });
    renderPage(undefined, true);

    await user.click(await screen.findByRole("button", { name: "添加 CPA 实例" }));
    const dialog = within(await screen.findByRole("dialog", { name: "添加 CPA 实例" }));
    const id = await dialog.findByRole("textbox", { name: /实例 ID/ });
    await user.type(id, "Demo/1");
    expect(dialog.getByRole("button", { name: "创建托管实例" })).toBeDisabled();

    await user.clear(id);
    await user.type(id, "demo-1");
    await user.type(dialog.getByRole("textbox", { name: "显示名称" }), "演示实例");
    expect(dialog.getByRole("checkbox", { name: "下次随 AMKR 自动启动" })).not.toBeChecked();
    const provider = dialog.getByRole("checkbox", { name: "同时创建同名供应商" });
    expect(provider).not.toBeChecked();
    await user.click(provider);
    await user.click(dialog.getByRole("button", { name: "创建托管实例" }));

    expect(await screen.findByRole("heading", { name: "演示实例" })).toBeVisible();
    expect(calls.filter((c) => c.method !== "GET")).toEqual([{
      path: "/api/cpa-workers",
      method: "POST",
      body: { id: "demo-1", label: "演示实例", auto_start: false, bind_provider: true, config_revision: "rev-1" },
    }]);
  });

  it("未声明托管能力时默认切外部接入，切回托管模式提示不可用", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage(undefined, true);

    await user.click(await screen.findByRole("button", { name: "添加 CPA 实例" }));
    const dialog = within(await screen.findByRole("dialog", { name: "添加 CPA 实例" }));
    await user.click(await dialog.findByRole("radio", { name: "本机托管实例" }));
    expect(await dialog.findByText(/当前无法创建托管实例/)).toBeVisible();
    expect(dialog.queryByRole("button", { name: "创建托管实例" })).not.toBeInTheDocument();
    expect(calls.some((c) => c.method !== "GET")).toBe(false);
  });

  it("托管实例锁定本地字段，保存连接与采集时保留托管标记且不回传管理密钥", async () => {
    const user = userEvent.setup();
    const worker = { worker: true, base_url: "http://127.0.0.1:9317", label: "托管" };
    const managedReport = {
      ...report,
      instances: [
        { id: "managed", label: "托管", base_url: worker.base_url, worker: { state: "running" }, ok: true, accounts: [] },
        report.instances[0],
      ],
    };
    const calls = installFetch({
      report: managedReport,
      instances: { managed: worker, other: { base_url: "https://external.test", management_key: "external" } },
    });
    renderPage(undefined, true);

    expect(await screen.findByRole("heading", { name: "托管" })).toBeVisible();
    await user.click(screen.getByRole("tab", { name: "配置与策略" }));
    await user.click(await screen.findByRole("button", { name: "编辑连接与采集" }));

    expect(await screen.findByDisplayValue("managed")).toBeDisabled();
    expect(screen.getByDisplayValue(worker.base_url)).toBeDisabled();
    expect(screen.queryByRole("button", { name: "移除实例" })).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
      config_revision: "rev-1",
      instances: {
        managed: { ...worker, collect_usage: false },
        other: { label: "", base_url: "https://external.test", management_key: "external", collect_usage: false },
      },
    }));
  });

  it("连接失败仍可启动托管进程，停止须确认；本机操作禁用时不允许启动", async () => {
    const user = userEvent.setup();
    const snapshot = (worker: unknown) => ({ ...report, instances: [report.instances[0], { ...report.instances[1], worker }] });
    const calls = installFetch({
      reports: [snapshot({ state: "failed", error: "进程异常退出" }), snapshot({ state: "running", pid: 8317 }), snapshot({ state: "disabled" })],
    });
    renderPage(undefined, true);

    await user.click(await screen.findByRole("button", { name: /备用 CPA/ }));
    expect(await screen.findByText("进程异常退出")).toBeVisible();

    await user.click(screen.getByRole("button", { name: "启动" }));
    expect(await screen.findByText(/PID 8317/)).toBeVisible();

    await user.click(screen.getByRole("button", { name: "停止" }));
    const stop = await screen.findByRole("button", { name: "确认停止" });
    expect(calls.filter((c) => c.method === "POST")).toEqual([{ method: "POST", path: "/api/cpa-instances/cpa-broken/worker/start", body: null }]);

    await user.click(stop);
    expect(await screen.findByText(/停止实例 cpa-broken 失败/)).toBeVisible();
    expect((await screen.findAllByText("控制已禁用")).length).toBeGreaterThan(0);
    for (const name of ["启动", "停止", "重启"]) expect(screen.getByRole("button", { name })).toBeDisabled();
  });

  it("托管上线清单第 4 步可检测停用的 worker 推理 Key 并经确认一键启用", async () => {
    const user = userEvent.setup();
    const hostedReport = {
      ...report,
      instances: [{
        id: "claude-local",
        label: "本地托管",
        base_url: "http://127.0.0.1:18317",
        worker: { state: "running", pid: 1001 },
        ok: true,
        linked_providers: ["claude-local"],
        accounts: [{ auth_index: "0", name: "a.json", provider: "claude", status: "active" }],
      }],
    };
    const calls = installFetch({
      report: hostedReport,
      providers: {
        config_revision: "rev-p9",
        providers: [{ id: "claude-local", base_url: "http://127.0.0.1:18317", keys: [{ name: "worker", enabled: false }] }],
      },
    });
    renderPage(undefined, true);

    const enableBtn = await screen.findByRole("button", { name: "一键启用推理 Key" });
    await user.click(enableBtn);
    await user.click(await screen.findByRole("button", { name: "确认启用" }));
    await waitFor(() => expect(calls.filter((c) => c.method === "PUT")).toEqual([
      { path: "/api/providers/claude-local/keys/worker", method: "PUT", body: { enabled: true, config_revision: "rev-p9" } },
    ]));
  });

  it("用量采集默认关，首次开启须确认移除事件，保存时保留既有采集配置", async () => {
    const user = userEvent.setup();
    const extReport = {
      ...report,
      instances: [
        { id: "first", label: "实例一", base_url: "https://a.test", ok: true, accounts: [] },
        { id: "second", label: "实例二", base_url: "https://b.test", ok: true, accounts: [] },
      ],
    };
    const calls = installFetch({
      report: extReport,
      instances: {
        first: { base_url: "https://a.test" },
        second: { base_url: "https://b.test", collect_usage: true },
      },
    });
    renderPage(undefined, true);

    expect(await screen.findByRole("heading", { name: "实例一" })).toBeVisible();
    await user.click(screen.getByRole("tab", { name: "配置与策略" }));
    await user.click(await screen.findByRole("button", { name: "编辑连接与采集" }));

    const toggle = await screen.findByRole("switch", { name: "逐账号用量采集" });
    expect(toggle).not.toBeChecked();
    await user.click(toggle);
    await user.click(screen.getByRole("button", { name: "保存更改" }));

    expect(await screen.findByText(/实例 first 的用量事件读取后会从 CPA 队列移除/)).toBeVisible();
    expect(calls.some((c) => c.method === "PUT")).toBe(false);
    await user.click(screen.getByRole("button", { name: "开启并保存" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toMatchObject({
      config_revision: "rev-1",
      instances: { first: { collect_usage: true }, second: { collect_usage: true } },
    }));
  });

  it("生图是最新请求时仍显示文本与生图两档，按各自周期计时；模型副本和图片不重复计入池", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    const now = Date.now();
    const observed_at = new Date(now - 60_000).toISOString();
    const text = {
      key: "codex/primary", label: "5 小时", resource: "text", window_minutes: 300, remaining: 0.5, observed_at,
      reset_at: new Date(now + 1_200_000).toISOString(),
      forecast: { status: "idle", capacity: { status: "estimated", remaining_tokens: 1_000_000, total_tokens: 2_000_000 } },
    };
    const image = {
      ...text, resource: "image", label: "24 小时", window_minutes: 1440, remaining: 0.7,
      reset_at: new Date(now + 7_200_000).toISOString(),
      image_quota: {
        requests: 4, images: 6, partial: true, remaining_images: 35,
        total_images: 50, per_image: 0.02, historical_per_image: 0.019, cycles: 3, confidence: "medium",
      },
    };
    const usage = { requests: 5, failed: 0, usage: [], image_requests: 4, images: 6 };
    Object.assign(data.instances[0].accounts[0], {
      windows: [image], display_windows: [text, image],
      model_quotas: { first: { windows: [text] }, second: { windows: [image] } },
      usage_today: usage,
      usage_month: { ...usage, image_requests: 5, unknown_image_requests: 1 },
    });
    Object.assign(data.instances[0].accounts[1], {
      display_windows: [{ ...image, window_minutes: 300 }],
      usage_today: { ...usage, image_requests: 1, images: undefined, unknown_image_requests: 1 },
      usage_month: { ...usage, image_requests: 1, images: 0 },
    });
    installFetch({ report: data });
    renderPage();

    // L1 表格直接呈现文本 + 生图两条轨道条与精简剩余张数。
    const row = (await screen.findByText("codex-main.json")).closest("tr")!;
    expect(within(row).getAllByRole("meter")).toHaveLength(2);
    expect(within(row).getByText("~35 张")).toBeVisible();

    // 点击进入 L3 详情抽屉查看完整生图估算与文本估算。
    await user.click(screen.getByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    expect(sheet.getByText("文本额度")).toBeVisible();
    expect(sheet.getByText("生图额度")).toBeVisible();
    expect(sheet.getByText("20 分钟后重置")).toBeVisible();
    expect(sheet.getByText("2 小时 0 分钟后重置")).toBeVisible();
    expect(sheet.getByText(/4 次生图请求 · 已知 6 张/)).toBeVisible();
    expect(sheet.getByText("部分覆盖")).toBeVisible();
    expect(sheet.getByText("约 35 张")).toBeVisible();
    expect(sheet.getByText("2 pp")).toBeVisible();
    expect(sheet.getByText(/历史单张均值：1\.9 pp（3 个周期）/)).toBeVisible();
    await user.click(sheet.getAllByRole("button", { name: "关闭" })[0]);

    // 第二个账号在 L3 用量统计页签区分张数未知和已知 0 张。
    await user.click(screen.getByText("claude-team.json"));
    const sheet2 = within(await screen.findByRole("dialog", { name: /claude-team\.json/ }));
    await user.click(sheet2.getByRole("tab", { name: "用量统计" }));
    expect(await sheet2.findByText("1 次生图请求 · 张数未知")).toBeVisible();
    expect(sheet2.getByText("1 次生图请求 · 已知 0 张")).toBeVisible();

    // 订阅管理「用量与容量」页签验证池汇总不含图片窗口且正确汇总生图张数。
    cleanup();
    renderPage(undefined, true);
    await user.click(await screen.findByRole("tab", { name: "用量与容量" }));
    expect(await screen.findByText("5 次生图请求 · 已知 6 张 · 1 次张数未知")).toBeVisible();
    expect(screen.getByText("5 小时 池预计剩余")).toBeVisible();
    expect(screen.getByText("覆盖 1/2 账号")).toBeVisible();
  });

  it("生图读数陈旧或周期已过时不展示张数预测，仍保留已观测的事实", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    const now = Date.now();
    const image = {
      resource: "image", label: "24 小时", remaining: 0.7, observed_at: new Date(now).toISOString(),
      image_quota: { requests: 1, images: 2, total_images: 50, remaining_images: 35, per_image: 0.02 },
    };
    Object.assign(data.instances[0].accounts[0], {
      display_windows: [
        { ...image, observed_at: new Date(now - 660_000).toISOString() },
        { ...image, reset_at: new Date(now - 60_000).toISOString() },
      ],
    });
    installFetch({ report: data });
    renderPage();

    // L1 标出读数过期且不展示张数预测。
    expect(await screen.findAllByText("读数过期")).toHaveLength(2);
    expect(screen.queryByText("~35 张")).toBeNull();

    // L3 详情抽屉保留上次观测事实并暂停预测。
    await user.click(screen.getByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    expect(sheet.getAllByText("数据已过期，暂停预测")).toHaveLength(2);
    expect(sheet.getAllByText("上次观测：1 次生图请求 · 已知 2 张")).toHaveLength(2);
    expect(sheet.queryByText(/约 35 张|生图容量估算/)).toBeNull();
  });

  it("账号与池按请求计价，保留失败请求的已知消耗，缺价与缺用量分开提示", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    const row = { upstream_model_id: "a", prompt_tokens: 255, completion_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, requests: 1 };
    const missing = { ...row, prompt_tokens: 0, incomplete: true, failed: true };
    const usage = [
      { ...row, prompt_tokens: 1_000_000, requests: 185 },
      { ...row, upstream_model_id: "b", completion_tokens: 1_000_000, prompt_tokens: 0, failed: true },
      { ...row, upstream_model_id: "unpriced-image", requests: 2 },
      missing,
    ];
    Object.assign(data.instances[0].accounts[0], {
      usage_today: { requests: 189, failed: 2, usage, incomplete: true, missing_requests: 1 },
      usage_month: { requests: 1, failed: 1, usage: [missing], incomplete: true, missing_requests: 1 },
    });
    Object.assign(data.instances[0].accounts[1], { usage_today: { requests: 1, failed: 0, usage: [row] } });
    installFetch({ report: data });
    renderPage();

    await user.click(await screen.findByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    await user.click(sheet.getByRole("tab", { name: "用量统计" }));
    expect(await sheet.findByText("≥ $7.00")).toBeVisible();
    expect(sheet.getByText(/已计价 186\/189（含失败 1）/)).toBeVisible();
    expect(sheet.getByText(/缺少单价：unpriced-image/)).toBeVisible();
    expect(sheet.getAllByText(/用量缺失 1 次/)).toHaveLength(2);
    await user.click(sheet.getAllByRole("button", { name: "关闭" })[0]);

    await user.click(screen.getByText("claude-team.json"));
    const sheet2 = within(await screen.findByRole("dialog", { name: /claude-team\.json/ }));
    await user.click(sheet2.getByRole("tab", { name: "用量统计" }));
    expect(await sheet2.findByText("$0.00051")).toBeVisible();

    cleanup();
    renderPage(undefined, true);
    await user.click(await screen.findByRole("tab", { name: "用量与容量" }));
    expect(await screen.findByText(/已计价 187\/190（含失败 1）/)).toBeVisible();
    expect(screen.getByText("≥ $7.00")).toBeVisible();
  });

  it("初估和沿用值仅展示于账号，不计入池；样本不足在 L3 详情给出剩余门槛", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    const cap = { status: "estimated", remaining_tokens: 500_000, total_tokens: 1_000_000 };
    const win = { window_minutes: 300, remaining: 0.5, label: "5 小时" };
    Object.assign(data.instances[0].accounts[0], {
      windows: [
        { ...win, forecast: { status: "warming", capacity: { ...cap, provisional: true } } },
        { ...win, window_minutes: 10080, label: "7 天", forecast: { status: "idle", capacity: { ...cap, retained: true, estimated_at: report.fetched_at } } },
        { ...win, forecast: { status: "idle", capacity: { status: "insufficient", reason: "drop", drop: 0.01, required_drop: 0.03 } } },
      ],
    });
    Object.assign(data.instances[0].accounts[1], { windows: [{ ...win, label: "主窗口", forecast: { status: "idle", capacity: cap } }] });
    installFetch({ report: data });
    renderPage();

    // L1 干净无噪音：不输出"容量暂不可估"长句。
    expect(await screen.findByText("codex-main.json")).toBeVisible();
    expect(screen.queryByText(/还需下降 2 个百分点/)).toBeNull();

    // 进入 L3 抽屉查看完整初估、沿用与门槛进度。
    await user.click(screen.getByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    expect(sheet.getByText("初估 · 低可信度")).toBeVisible();
    expect(sheet.getByText(`估计于 ${formatDateTime(report.fetched_at)}`)).toBeVisible();
    expect(sheet.getByText(/还需下降 2 个百分点/)).toBeVisible();

    // 池容量仅计入第二个账号的 5h 正式估计，不计入初估与沿用值。
    cleanup();
    renderPage(undefined, true);
    await user.click(await screen.findByRole("tab", { name: "用量与容量" }));
    expect(await screen.findByText("5 小时 池预计剩余")).toBeVisible();
    expect(screen.getByText("覆盖 1/2 账号")).toBeVisible();
    expect(screen.queryByText("7 天 池预计剩余")).toBeNull();
  });

  it("账号池分窗汇总且不重复计入，旧版缺失标记保留已知金额，L3 展示历史误差和利用率", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    const pool = data.instances[0];
    const usage = [{ upstream_model_id: "a", prompt_tokens: 1_000_000, completion_tokens: 0, cache_read_input_tokens: 500_000, cache_creation_input_tokens: 250_000 }];
    const capacity = { status: "estimated", remaining_tokens: 2_500_000, total_tokens: 5_000_000, drop: 0.2, usage };
    const analysis = { typical_tokens: 5_000_000, cycles: 4, confidence: "medium", backtests: 6, mae: 0.034, utilization: 0.92, utilization_cycles: 3 };
    const five = { label: "5 小时", remaining: 0.5, forecast: { status: "sustainable", capacity, analysis } };
    const week = { window: "weekly", remaining: 0.2, forecast: { status: "early", capacity: { ...capacity, remaining_tokens: 1_000_000 } } };
    Object.assign(pool, { usage_status: "active" });
    Object.assign(pool.accounts[0], { windows: [five, week], usage_today: { requests: 3, failed: 1, usage } });
    Object.assign(pool.accounts[1], { windows: [five, five], usage_today: { requests: 4, failed: 0, usage }, usage_month: { requests: 5, failed: 0, usage, incomplete: true } });
    installFetch({ report: data });
    renderPage(undefined, true);

    await user.click(await screen.findByRole("tab", { name: "用量与容量" }));
    expect(await screen.findByText("采集中")).toBeVisible();
    expect(await screen.findByText("5 小时 池预计剩余")).toBeVisible();
    expect(screen.getByText("2.5M")).toBeVisible();
    expect(screen.getByText("等效 $5.00")).toBeVisible();
    expect(screen.getByText("7 天 池预计剩余")).toBeVisible();
    expect(screen.getByText("等效 $2.00")).toBeVisible();
    expect(screen.getByText("$4.00")).toBeVisible();
    expect(screen.getByText("≥ $2.00")).toBeVisible();

    // 回到账号资源打开 L3 抽屉检查历史分析结构化指标。
    cleanup();
    renderPage();
    await user.click(await screen.findByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    expect(sheet.getByText("3.4 pp")).toBeVisible();
    expect(sheet.getByText("6 次回测")).toBeVisible();
    expect(sheet.getByText("92%")).toBeVisible();
  });

  it("按实际模型和缓存计价反推整窗，部分缺价保留 Token、不显示部分金额", async () => {
    const user = userEvent.setup();
    const cached = currentIndex() != null;
    const data = structuredClone(report);
    const usage = [
      { upstream_model_id: "a", prompt_tokens: 1_000_000, cache_read_input_tokens: 500_000, cache_creation_input_tokens: 250_000, completion_tokens: 0 },
      { upstream_model_id: "b", prompt_tokens: 0, completion_tokens: 1_000_000, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 },
    ];
    const capacity = { status: "estimated", requests: 30, drop: 0.2, total_tokens: 10_000_000, remaining_tokens: 5_000_000, usage };
    Object.assign(data.subscriptions[0].windows[0], { forecast: { status: "sustainable", capacity } });
    Object.assign(data.instances[0].accounts[1].windows[0], {
      forecast: {
        status: "unknown",
        capacity: {
          ...capacity, remaining_tokens: 1_500_000,
          usage: [usage[0], { ...usage[1], upstream_model_id: "missing" }],
        },
      },
    });
    Object.assign(data.instances[0].accounts[0].windows[0], { reset_at: null, forecast: { status: "warming", capacity: { status: "ambiguous" } } });
    const calls = installFetch({ report: data });
    renderPage();

    expect(await screen.findByText("~5M · $17.50")).toBeVisible();
    await user.click(screen.getByText("OpenCode Go"));
    const subSheet = within(await screen.findByRole("dialog", { name: /OpenCode Go/ }));
    expect(subSheet.getByText("10M Token")).toBeVisible();
    expect(subSheet.getByText("等效 $35.00")).toBeVisible();
    expect(subSheet.getByText("30 次请求")).toBeVisible();
    await user.click(subSheet.getAllByRole("button", { name: "关闭" })[0]);

    await user.click(screen.getByText("claude-team.json"));
    const partialSheet = within(await screen.findByRole("dialog", { name: /claude-team\.json/ }));
    expect(partialSheet.getByText("1.5M Token")).toBeVisible();
    expect(partialSheet.getByText("用量或模型单价不全，不估算金额")).toBeVisible();
    expect(partialSheet.queryByText(/\$/)).toBeNull();
    await user.click(partialSheet.getAllByRole("button", { name: "关闭" })[0]);

    await user.click(screen.getByText("codex-main.json"));
    const ambSheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    expect(ambSheet.getByText("无法确定请求归属")).toBeVisible();
    expect(calls.filter(({ path }) => path === "/ui/pricing.json")).toHaveLength(cached ? 0 : 1);
  });

  it("CPA 和直接订阅按百分点展示预测，样本不足仍可显示预算，过期不显示旧速度", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    const now = Date.now();
    const exhaustAt = new Date(now + 1_200_000).toISOString();
    Object.assign(data.instances[0].accounts[0].windows[0], {
      reset_at: new Date(now + 3_600_000).toISOString(),
      forecast: {
        status: "early", rate_per_hour: 0.12, budget_per_hour: 0.04, exhaust_at: exhaustAt,
        trend: [{ at: new Date(now - 1_800_000).toISOString(), remaining: 0.1 }, { at: new Date(now).toISOString(), remaining: 0.04 }],
      },
    });
    Object.assign(data.instances[0].accounts[1].windows[0], {
      forecast: { status: "early", exhaust_at: new Date(now - 60_000).toISOString(), rate_per_hour: 0.99 },
    });
    Object.assign(data.subscriptions[0].windows[0], { forecast: { status: "warming", budget_per_hour: 0.00001 } });
    installFetch({ report: data });
    renderPage();

    // L1 上仅显示高价值预警与迷你趋势，不显示过期旧速度。
    expect(await screen.findByRole("img", { name: /剩余额度趋势：.*10\.0% → .*4\.0%/ })).toBeInTheDocument();
    expect(screen.getByText("读数过期")).toBeInTheDocument();
    expect(screen.queryByText(/99/)).not.toBeInTheDocument();

    // 进入 L3 抽屉核对完整消耗与预算百分点读数。
    await user.click(screen.getByText("codex-main.json"));
    const s1 = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    expect(s1.getByText(`预计 ${formatDateTime(exhaustAt)} 耗尽`)).toBeInTheDocument();
    expect(s1.getByText(/当前消耗/)).toHaveTextContent("12");
    expect(s1.getByText(/安全预算/)).toHaveTextContent("4");
    await user.click(s1.getAllByRole("button", { name: "关闭" })[0]);

    await user.click(screen.getByText("OpenCode Go"));
    const s2 = within(await screen.findByRole("dialog", { name: /OpenCode Go/ }));
    expect(s2.getByText(/安全预算/)).toHaveTextContent("<0.01");
  });

  it("额度显示剩余比例，并在 5% / 20% 处标出 critical / warn，按紧急度优先排序", async () => {
    installFetch();
    renderPage();
    const meters = await screen.findAllByRole("meter");
    expect(meters.map((meter) => meter.getAttribute("aria-valuenow"))).toEqual(expect.arrayContaining(["0.04", "0.15", "0.5"]));
    const critical = screen.getByLabelText(/5h 剩余额度 4%/).closest("[data-tone]");
    const warning = screen.getByLabelText(/每周 剩余额度 15%/).closest("[data-tone]");
    expect(critical?.getAttribute("data-tone")).toBe("critical");
    expect(warning?.getAttribute("data-tone")).toBe("warn");

    // 紧急度排序：4% 的 codex-main 排在 15% 的 claude-team 之前，50% 的 OpenCode Go 排在最后。
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("codex-main.json");
    expect(rows[1]).toHaveTextContent("claude-team.json");
    expect(rows[2]).toHaveTextContent("OpenCode Go");
  });

  it("搜索跨实例生效，且单个实例失败不影响另一个实例", async () => {
    const user = userEvent.setup();
    installFetch();
    renderPage();
    expect(await screen.findAllByText("主力 CPA")).toHaveLength(2);
    expect(screen.getByText("无法连接 CPA: connection refused")).toBeInTheDocument();
    await user.type(screen.getByLabelText("搜索账号、邮箱、供应商或项目"), "claude-team");
    await waitFor(() => expect(screen.queryByText("codex-main.json")).not.toBeInTheDocument());
    expect(screen.getAllByText("claude-team.json").length).toBeGreaterThan(0);
    expect(screen.getByText("主力 CPA")).toBeInTheDocument();
  });

  it("刷新只发一次账号请求，且不清空搜索框", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();
    const search = await screen.findByLabelText("搜索账号、邮箱、供应商或项目");
    await user.type(search, "codex");
    const before = calls.filter((call) => call.path === "/api/cpa-accounts").length;
    await user.click(screen.getByRole("button", { name: "刷新" }));
    await waitFor(() => expect(calls.filter((call) => call.path === "/api/cpa-accounts").length).toBe(before + 1));
    expect(search).toHaveValue("codex");
    await waitFor(() => expect(document.activeElement).toBe(search));
  });

  it("页面每 60 秒自动刷新一次账号读数", async () => {
    vi.useFakeTimers();
    try {
      const calls = installFetch();
      const reads = () => calls.filter((call) => call.path === "/api/cpa-accounts").length;
      renderPage();
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      expect(reads()).toBe(1);
      expect(screen.getByText(/每 60 秒自动刷新/)).toBeInTheDocument();

      await act(async () => { await vi.advanceTimersByTimeAsync(59_999); });
      expect(reads()).toBe(1);

      await act(async () => { await vi.advanceTimersByTimeAsync(1); });
      expect(reads()).toBe(2);
    } finally {
      cleanup();
      vi.useRealTimers();
    }
  });

  it("30 秒内切回标签页不重复扇出，读数过期后切回才补刷", async () => {
    vi.useFakeTimers();
    try {
      const calls = installFetch();
      const reads = () => calls.filter((call) => call.path === "/api/cpa-accounts").length;
      renderPage();
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      expect(reads()).toBe(1);

      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(reads()).toBe(1);

      await act(async () => { await vi.advanceTimersByTimeAsync(31_000); });
      expect(reads()).toBe(1);
      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(reads()).toBe(2);
    } finally {
      focusManager.setFocused(undefined);
      cleanup();
      vi.useRealTimers();
    }
  });

  it("60 秒自动刷新不打断筛选与「添加 CPA 实例」里正在编辑的内容", async () => {
    vi.useFakeTimers();
    try {
      installFetch();
      renderPage(undefined, true);
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });

      const search = screen.getByLabelText("搜索实例内账号");
      fireEvent.change(search, { target: { value: "codex" } });
      fireEvent.click(screen.getByRole("radio", { name: /可用/ }));
      expect(screen.getByText("显示 1 / 2")).toBeInTheDocument();

      fireEvent.click(screen.getByRole("button", { name: "添加 CPA 实例" }));
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      const dialog = screen.getByRole("dialog", { name: "添加 CPA 实例" });
      const idInput = within(dialog).getByLabelText(/实例 ID/);
      fireEvent.change(idInput, { target: { value: "cpa-new" } });

      await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });

      expect(search).toHaveValue("codex");
      expect(screen.getByText("显示 1 / 2")).toBeInTheDocument();
      expect(within(dialog).getByLabelText(/实例 ID/)).toHaveValue("cpa-new");
    } finally {
      cleanup();
      vi.useRealTimers();
    }
  });

  it("保存外部实例后同时失效 settings", async () => {
    const user = userEvent.setup();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const invalidate = vi.spyOn(client, "invalidateQueries");
    installFetch({ settings: { config_revision: "rev-1", settings: {} } });
    renderPage(client, true);

    await user.click(await screen.findByRole("button", { name: "添加 CPA 实例" }));
    const dialog = within(await screen.findByRole("dialog", { name: "添加 CPA 实例" }));
    await user.type(await dialog.findByLabelText(/实例 ID/), "cpa-ext");
    await user.type(dialog.getByLabelText(/实例地址/), "http://127.0.0.1:9999");
    await user.click(dialog.getByRole("button", { name: "保存外部实例" }));

    await waitFor(() => expect(
      invalidate.mock.calls.some(([arg]) => (
        JSON.stringify((arg as { queryKey?: unknown } | undefined)?.queryKey) === JSON.stringify(queryKeys.settings())
      )),
    ).toBe(true));
  });

  it("仅对支持的账号显示速度设置，保存时定位到单个凭据，用量区分实发与上游档位", async () => {
    const user = userEvent.setup();
    const data = structuredClone(report);
    Object.assign(data.instances[0].accounts[0], {
      service_tier_policy: "fast",
      usage_today: { requests: 2, failed: 0, usage: [{
        upstream_model_id: "a", prompt_tokens: 1000000, completion_tokens: 0, cache_read_input_tokens: 0,
        cache_creation_input_tokens: 0, requests: 2, service_tier: "auto", effective_service_tier: "priority", response_service_tier: "ultrafast",
      }] },
    });
    const calls = installFetch({ report: data });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    renderPage(client);
    expect(await screen.findByText("强制 Fast")).toBeVisible();
    await user.click(screen.getByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    await user.click(sheet.getByRole("tab", { name: "用量统计" }));
    await user.click(await sheet.findByText("推理档位明细"));
    expect(sheet.getByText("auto → priority → ultrafast")).toBeVisible();
    expect(sheet.queryByText("$2.00")).not.toBeInTheDocument();
    await user.click(sheet.getByRole("tab", { name: "运维与诊断" }));
    await user.selectOptions(sheet.getByLabelText("推理速度"), "standard");
    await user.type(sheet.getByLabelText("备注"), "test");
    act(() => { client.setQueryData(queryKeys.cpaAccounts(), report); });
    await waitFor(() => expect(sheet.getByRole("button", { name: "保存到 CPA" })).toBeDisabled());
    expect(sheet.getByLabelText("推理速度")).toHaveValue("standard");
    act(() => { client.setQueryData(queryKeys.cpaAccounts(), data); });
    await waitFor(() => expect(sheet.getByRole("button", { name: "保存到 CPA" })).toBeEnabled());
    await user.click(sheet.getByRole("button", { name: "保存到 CPA" }));
    await waitFor(() => expect(calls.find((c) => c.path.endsWith("/accounts/fields"))?.body).toEqual({
      auth_index: "0", name: "codex-main.json", service_tier_policy: "standard", note: "test",
    }));
  });

  it("重置卡 404 时在 L3 抽屉隐藏重置卡区块", async () => {
    const user = userEvent.setup();
    installFetch({ resetStatus: 404 });
    renderPage();

    await user.click(await screen.findByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    await user.click(sheet.getByRole("tab", { name: "运维与诊断" }));
    expect(sheet.queryByLabelText("推理速度")).not.toBeInTheDocument();
    await user.click(await sheet.findByRole("button", { name: "查询重置卡" }));
    await waitFor(() => expect(sheet.queryByRole("button", { name: "查询重置卡" })).not.toBeInTheDocument());
  });

  it("重新检测仅提交当前账号，不强制清除其他原因的冷却", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();
    await user.click(await screen.findByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    await user.click(sheet.getByRole("button", { name: "重新检测" }));
    expect(await screen.findByText(/已解除 1 条 AMKR 冻结。CPA 冷却已保留/)).toBeInTheDocument();
    expect(calls.filter((c) => c.method === "POST")).toEqual([
      { path: "/api/cpa-instances/cpa-main/accounts/quota-recheck", method: "POST", body: { auth_index: "0" } },
    ]);
    await waitFor(() => expect(calls.filter((c) => c.path === "/api/cpa-accounts").length).toBeGreaterThan(1));
  });

  it("使用重置卡必须经过危险确认，默认不带 credit_id，无需重置时不报成功", async () => {
    const user = userEvent.setup();
    const calls = installFetch({ useOutcome: "nothing_to_reset" });
    renderPage();

    await user.click(await screen.findByText("codex-main.json"));
    const sheet = within(await screen.findByRole("dialog", { name: /codex-main\.json/ }));
    await user.click(sheet.getByRole("tab", { name: "运维与诊断" }));
    await user.click(await sheet.findByRole("button", { name: "查询重置卡" }));
    expect(await sheet.findByText("2 次")).toBeVisible();

    await user.click(sheet.getByRole("button", { name: "使用一张" }));
    const dialogs = await screen.findAllByRole("dialog");
    const confirmDialog = within(dialogs[dialogs.length - 1]);
    expect(confirmDialog.getByText(/默认使用最快过期的一张/)).toBeInTheDocument();
    expect(calls.filter((call) => call.path === "/api/cpa-reset-credits/use")).toHaveLength(0);

    await user.click(confirmDialog.getByRole("button", { name: "使用一张" }));
    await waitFor(() => expect(calls.filter((call) => call.path === "/api/cpa-reset-credits/use")).toHaveLength(1));
    const useCall = calls.find((call) => call.path === "/api/cpa-reset-credits/use");
    expect(useCall?.body).toMatchObject({ instance: "cpa-main", auth_index: "0" });
    expect(useCall?.body).not.toHaveProperty("credit_id");
    expect(await screen.findByText("当前额度无需重置。")).toBeInTheDocument();
    expect(screen.queryByText(/重置卡已使用/)).not.toBeInTheDocument();
  });

  describe("额度冻结", () => {
    const resetAt = new Date(Date.now() + 2 * 3_600_000).toISOString();
    const subscriptionReason = "本月窗口已用尽（剩余 0%），额度重置后自动解除";

    function frozenSubscription(freezeOverrides: Record<string, unknown> = {}) {
      return {
        ...report.subscriptions[0],
        freeze: {
          provider_id: "opencode",
          key_name: "team",
          vendor: "OpenCode Go",
          scope: "subscription",
          window_label: "本月",
          remaining: 0,
          status: "rejected",
          trigger: "hard",
          reset_at: resetAt,
          expires_at: resetAt,
          reason: subscriptionReason,
          ...freezeOverrides,
        },
      };
    }

    function frozenSubscriptionReport(freezeOverrides: Record<string, unknown> = {}) {
      const subscription = frozenSubscription(freezeOverrides);
      return {
        ...report,
        guard: {
          enabled: true,
          interval_seconds: 60,
          threshold_5h: 0.1,
          threshold_7d: 0,
          last_evaluated_at: "2026-10-24T17:00:00+08:00",
          last_error: "",
        },
        freezes: [subscription.freeze],
        subscriptions: [subscription],
      };
    }

    function clearedSubscriptionReport() {
      return { ...report, freezes: [], subscriptions: [report.subscriptions[0]] };
    }

    function allExhaustedReport() {
      const base = report.instances[0];
      return {
        ...report,
        guard: { enabled: true, interval_seconds: 60 },
        freezes: [
          {
            provider_id: "cpa-main", key_name: "key-a", scope: "cpa_instance", instance_id: "cpa-main",
            window_label: "5 小时", remaining: 0, status: "rejected", expires_at: resetAt, reason: "5 小时窗口已用尽",
          },
          {
            provider_id: "cpa-main", key_name: "key-b", scope: "cpa_instance", instance_id: "cpa-main",
            window_label: "每周", remaining: 0, status: "rejected", expires_at: resetAt, reason: "每周窗口已用尽",
          },
        ],
        instances: [
          {
            ...base,
            linked_providers: ["openai", "deepseek"],
            all_accounts_exhausted: true,
            frozen_keys: [
              { provider_id: "cpa-main", key_name: "key-a" },
              { provider_id: "cpa-main", key_name: "key-b" },
            ],
            accounts: base.accounts.map((account) => ({ ...account, quota_exhausted: true })),
          },
          report.instances[1],
        ],
      };
    }

    it("订阅冻结在顶部处置条与表格同步显示，解冻后同时失效账号资源与冻结列表", async () => {
      const user = userEvent.setup();
      const calls = installFetch({ reports: [frozenSubscriptionReport(), clearedSubscriptionReport()] });
      const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
      const invalidate = vi.spyOn(client, "invalidateQueries");
      renderPage(client);

      expect(await screen.findByText("冻结 Key")).toBeInTheDocument();
      const strip = await screen.findByRole("status", { name: "当前冻结的 Key" });
      expect(within(strip).getByText("额度冻结")).toBeInTheDocument();
      expect(within(strip).getByText(subscriptionReason)).toBeInTheDocument();
      expect(within(strip).getByText(/自动解冻/)).toBeInTheDocument();

      await user.click(within(strip).getByRole("button", { name: "解除冻结" }));
      await waitFor(() => expect(
        calls.filter((call) => call.method === "DELETE" && call.path === "/api/quota-freezes/opencode/team"),
      ).toHaveLength(1));
      await waitFor(() => expect(calls.filter((call) => call.path === "/api/cpa-accounts")).toHaveLength(2));
      await waitFor(() => expect(screen.queryByRole("status", { name: "当前冻结的 Key" })).not.toBeInTheDocument());

      const invalidatedKeys = invalidate.mock.calls.map(
        ([arg]) => JSON.stringify((arg as { queryKey?: unknown } | undefined)?.queryKey),
      );
      expect(invalidatedKeys).toEqual(expect.arrayContaining([
        JSON.stringify(queryKeys.cpaAccounts()),
        JSON.stringify(queryKeys.quotaFreezes()),
      ]));
      expect(await screen.findByText(/已解除 opencode · team 的额度冻结/)).toBeInTheDocument();
    });

    it("账号资源页顶部处置条可直接解冻 CPA 实例冻结 Key，无需跨页寻找", async () => {
      const user = userEvent.setup();
      const calls = installFetch({ reports: [allExhaustedReport(), clearedSubscriptionReport()] });
      renderPage();

      const strip = await screen.findByRole("status", { name: "当前冻结的 Key" });
      expect(within(strip).getByText(/cpa-main · key-a/)).toBeInTheDocument();
      expect(within(strip).getByText(/cpa-main · key-b/)).toBeInTheDocument();
      await user.click(within(strip).getAllByRole("button", { name: "解除冻结" })[0]);
      await waitFor(() => expect(
        calls.filter((call) => call.method === "DELETE" && call.path === "/api/quota-freezes/cpa-main/key-a"),
      ).toHaveLength(1));
    });

    it("threshold 冻结显示提前冻结徽标，倒计时仍以 expires_at 自动解冻为准", async () => {
      installFetch({
        report: frozenSubscriptionReport({
          trigger: "threshold",
          threshold: 0.05,
          remaining: 0.03,
          reset_at: new Date(Date.now() + 46 * 60_000).toISOString(),
          expires_at: new Date(Date.now() + 2 * 60_000).toISOString(),
        }),
      });
      renderPage();

      const strip = await screen.findByRole("status", { name: "当前冻结的 Key" });
      expect(within(strip).getByText("提前冻结")).toBeInTheDocument();
      expect(within(strip).queryByText("额度冻结")).not.toBeInTheDocument();
      expect(within(strip).getByText(/2 分钟后自动解冻/)).toBeInTheDocument();
      expect(within(strip).queryByText(/46 分钟/)).not.toBeInTheDocument();
    });

    it("冻结到 expires_at 自动重新拉取账号资源，冻结处置条自动消失", async () => {
      const expiresAt = new Date(Date.now() + 500).toISOString();
      const calls = installFetch({
        reports: [
          frozenSubscriptionReport({ expires_at: expiresAt }),
          clearedSubscriptionReport(),
        ],
      });
      renderPage();

      expect(await screen.findByRole("status", { name: "当前冻结的 Key" })).toBeInTheDocument();
      await waitFor(
        () => expect(calls.filter((call) => call.path === "/api/cpa-accounts")).toHaveLength(2),
        { timeout: 3000 },
      );
      await waitFor(() => expect(screen.queryByRole("status", { name: "当前冻结的 Key" })).not.toBeInTheDocument());
    });

    it("账号低于底限时显示 warn 徽标，实例冻结条说明全部账号低于底限", async () => {
      const base = report.instances[0];
      const belowFloorFreeze = {
        provider_id: "cpa-main",
        key_name: "key-a",
        scope: "cpa_instance",
        instance_id: "cpa-main",
        window_label: "5 小时",
        remaining: 0.03,
        status: "allowed",
        trigger: "threshold",
        threshold: 0.05,
        expires_at: resetAt,
        reason: "5 小时窗口剩余 3%，低于 5% 底限",
      };
      installFetch({
        report: {
          ...report,
          guard: { enabled: true, interval_seconds: 60, threshold_5h: 0.05, threshold_7d: 0 },
          freezes: [belowFloorFreeze],
          instances: [
            {
              ...base,
              all_accounts_exhausted: false,
              all_accounts_below_floor: true,
              frozen_keys: [{ provider_id: "cpa-main", key_name: "key-a" }],
              accounts: base.accounts.map((account) => ({ ...account, quota_below_floor: true })),
            },
            report.instances[1],
          ],
        },
      });
      renderPage(undefined, true);

      expect(await screen.findByText(/实例内全部账号额度均已低于冻结底限，已冻结 1 把关联 Key/)).toBeInTheDocument();
      expect(screen.getAllByText("低于底限")).toHaveLength(2);
      expect(screen.queryByText("额度用尽")).not.toBeInTheDocument();

      const strip = screen.getByRole("status", { name: "当前冻结的 Key" });
      expect(within(strip).getByText(/cpa-main · key-a/)).toBeInTheDocument();
      expect(within(strip).getByRole("button", { name: "解除冻结" })).toBeInTheDocument();
    });

    it("实例策略关闭时隐藏实例联动文案，但保留账号额度事实徽标", async () => {
      const user = userEvent.setup();
      installFetch({
        report: allExhaustedReport(),
        settings: {
          config_revision: "rev-1",
          settings: {
            quota_freeze_policies: [
              { scope: "cpa_instance", target: "cpa-main", enabled: false },
            ],
          },
        },
      });
      renderPage(undefined, true);

      expect(await screen.findAllByText("额度用尽")).toHaveLength(2);
      expect(screen.queryByText(/实例内全部账号额度均已用尽/)).not.toBeInTheDocument();

      await user.click(screen.getByRole("tab", { name: "配置与策略" }));
      expect(await screen.findByText("已关闭自动冻结")).toBeInTheDocument();
    });

    it("实例内账号全部耗尽时显示联动处置条，逐把解冻并刷新", async () => {
      const user = userEvent.setup();
      const calls = installFetch({ reports: [allExhaustedReport(), clearedSubscriptionReport()] });
      renderPage(undefined, true);

      expect(await screen.findByText(/实例内全部账号额度均已用尽，已冻结 2 把关联 Key/)).toBeInTheDocument();
      expect(screen.getAllByText("额度用尽")).toHaveLength(2);

      const strip = screen.getByRole("status", { name: "当前冻结的 Key" });
      const rows = within(strip).getAllByRole("listitem");
      expect(rows).toHaveLength(2);
      expect(within(rows[0]).getByText(/cpa-main · key-a/)).toBeInTheDocument();
      expect(within(rows[1]).getByText(/cpa-main · key-b/)).toBeInTheDocument();
      expect(within(strip).getAllByRole("button", { name: "解除冻结" })).toHaveLength(2);

      await user.click(within(strip).getAllByRole("button", { name: "解除冻结" })[0]);
      await waitFor(() => expect(
        calls.filter((call) => call.method === "DELETE" && call.path === "/api/quota-freezes/cpa-main/key-a"),
      ).toHaveLength(1));
      await waitFor(() => expect(screen.queryByText(/实例内全部账号额度均已用尽/)).not.toBeInTheDocument());
    });

    it("顶层 freezes 缺省时用逐条 freeze 字段兜底，计数与处置条一致", async () => {
      installFetch({
        report: {
          ...report,
          guard: { enabled: true, interval_seconds: 60 },
          subscriptions: [frozenSubscription()],
        },
      });
      renderPage();

      const strip = await screen.findByRole("status", { name: "当前冻结的 Key" });
      expect(within(strip).getByText("额度冻结")).toBeInTheDocument();
      const alertLabel = screen.getByText("额度告警");
      const metricStrip = alertLabel.parentElement?.parentElement as HTMLElement;
      const freezeLabel = within(metricStrip).getByText("冻结 Key");
      expect(within(freezeLabel.parentElement as HTMLElement).getByText("1")).toBeInTheDocument();
    });
  });
});
