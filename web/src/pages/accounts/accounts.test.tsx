// 账号资源页验收：额度口径、故障隔离、刷新请求数、重置卡按需读取与危险确认，
// 以及额度冻结的展示与手工解冻（徽标/原因/倒计时、实例级联动横幅、刷新范围）。

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Toaster } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ConfirmProvider } from "@/components/ui/ConfirmProvider";
import { SecretProvider } from "@/components/ui/SecretDialog";
import { formatDateTime } from "@/lib/format";
import { currentIndex } from "@/lib/pricing";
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
  report?: unknown;
  /** 按顺序回放账号资源响应；用完之后重复最后一份（模拟解冻后的重新读取）。 */
  reports?: unknown[];
  /** 页面读取账号冻结策略所用的 settings 响应。 */
  settings?: unknown;
} = {}): Call[] {
  const calls: Call[] = [];
  let accountReads = 0;
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    const method = init?.method ?? "GET";
    let body: unknown = null;
    try { body = init?.body ? JSON.parse(String(init.body)) : null; } catch { body = init?.body; }
    calls.push({ path: url.pathname, method, body });
    if (url.pathname === "/ui/pricing.json") return json({ models: {
      a: { input: 2, output: 8, cache_read: 1, cache_write: 4 },
      b: { input: 1, output: 5 },
    } });
    if (url.pathname === "/api/cpa-accounts") {
      const queue = options.reports;
      const current = queue ? queue[Math.min(accountReads, queue.length - 1)] : options.report ?? report;
      accountReads += 1;
      return json(current);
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
      return json({ instance: "cpa-main", auth_index: "0", credit_id: "c1" });
    }
    if (url.pathname === "/api/cpa-instances") return json({ config_revision: "rev-1", instances: options.instances ?? {}, can_create_worker: options.canCreateWorker });
    if (url.pathname === "/api/cpa-workers" && method === "POST") return json({ id: "demo-1", base_url: "http://127.0.0.1:18317", worker: { state: "stopped" } });
    if (url.pathname === "/api/providers/plain/keys/backup" && method === "PUT") return json({ enabled: true });
    if (url.pathname === "/api/cpa-instances/cpa-broken/worker/start" && method === "POST") return json({ state: "running", pid: 8317 });
    if (url.pathname === "/api/settings" && options.settings !== undefined) return json(options.settings);
    return json({ detail: "not found" }, 404);
  }));
  return calls;
}

beforeEach(() => {
  cleanup();
  localStorage.clear();
});

afterEach(() => {
  cleanup();
  window.history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
});

describe("账号资源页", () => {
  it("三种来源共用筛选，普通 Key 只提交启停与版本，不取管理清单", async () => {
    const user = userEvent.setup();
    const calls = installFetch({ report: { ...report, config_revision: "rev-key", provider_keys: [
      { provider_id: "plain", key_name: "backup", enabled: false, models: ["image-local"] },
    ] } });
    renderPage();
    expect(await screen.findByText("显示 4 / 4 个账号")).toBeVisible();
    expect(screen.queryByText("管理实例")).toBeNull();
    expect(screen.queryByText("运行组件")).toBeNull();
    const search = screen.getByLabelText("搜索账号、邮箱、供应商或项目");
    await user.type(search, "image-local");
    expect(screen.getByText("显示 1 / 4 个账号")).toBeVisible();
    expect(screen.queryByText("OpenCode Go")).toBeNull();
    await user.click(screen.getByRole("button", { name: "启用" }));
    await user.click(await screen.findByText("确认启用"));
    await waitFor(() => expect(calls.filter(c => c.method === "PUT")).toEqual([
      { path: "/api/providers/plain/keys/backup", method: "PUT", body: { enabled: true, config_revision: "rev-key" } },
    ]));
    await user.clear(search);
    await user.selectOptions(screen.getByLabelText("资源来源"), "direct");
    expect(screen.getByText("OpenCode Go")).toBeVisible();
    expect(screen.queryByText("backup")).toBeNull();
    expect(calls.some(c => ["/api/providers", "/api/cpa-instances"].includes(c.path))).toBe(false);
  });

  it("订阅管理只列 CPA，点击索引为 0 的账号能定位并清除范围", async () => {
    installFetch();
    renderPage(undefined, true);
    const link = await screen.findByRole("link", { name: "codex-main.json" });
    expect(link).toHaveAttribute("href", "#/accounts?instance=cpa-main&account=0");
    expect(screen.queryByText("OpenCode Go")).toBeNull();
    cleanup();
    window.history.replaceState(null, "", link.getAttribute("href")!);
    renderPage();
    expect(await screen.findByText("codex-main.json")).toBeVisible();
    expect(screen.queryByText("claude-team.json")).toBeNull();
    fireEvent.click(screen.getByText(/清除筛选/));
    expect(await screen.findByText("claude-team.json")).toBeVisible();
  });

  it("托管实例单独创建，不发整表、密钥或启动指令，成功刷新卡片", async () => {
    const user = userEvent.setup();
    const worker = { id: "demo-1", label: "演示实例", base_url: "http://127.0.0.1:18317", worker: { state: "stopped" }, ok: false, accounts: [] };
    const calls = installFetch({ canCreateWorker: true, instances: { other: { management_key: "external" } },
      reports: [report, { ...report, instances: [worker] }] });
    renderPage(undefined, true);
    await user.click(await screen.findByRole("button", { name: "新建托管实例" }));
    const dialog = within(await screen.findByRole("dialog", { name: "新建托管实例" }));
    const id = dialog.getByRole("textbox", { name: /实例 ID/ });
    await user.type(id, "Demo/1");
    expect(dialog.getByRole("button", { name: "创建实例" })).toBeDisabled();
    await user.clear(id);
    await user.type(id, "demo-1");
    await user.type(dialog.getByRole("textbox", { name: "显示名称" }), "演示实例");
    expect(dialog.getByRole("checkbox", { name: "下次随 AMKR 启动" })).not.toBeChecked();
    const provider = dialog.getByRole("checkbox", { name: "同时创建同名供应商" });
    expect(provider).not.toBeChecked();
    await user.click(provider);
    await user.click(dialog.getByRole("button", { name: "创建实例" }));
    expect(await screen.findByText("演示实例")).toBeVisible();
    expect(calls.filter((c) => c.method !== "GET")).toEqual([{ path: "/api/cpa-workers", method: "POST", body: {
      id: "demo-1", label: "演示实例", auto_start: false, bind_provider: true, config_revision: "rev-1",
    } }]);
  });

  it("未声明创建权限时只提示本机运维条件", async () => {
    const calls = installFetch();
    renderPage(undefined, true);
    fireEvent.click(await screen.findByRole("button", { name: "新建托管实例" }));
    expect(await screen.findByText(/当前无法创建/)).toBeVisible();
    expect(screen.queryByRole("button", { name: "创建实例" })).not.toBeInTheDocument();
    expect(calls.some((c) => c.method !== "GET")).toBe(false);
  });

  it("托管实例锁定本地字段，保存时保留托管标记且不回传管理密钥", async () => {
    const user = userEvent.setup();
    const worker = { worker: true, base_url: "http://127.0.0.1:9317", label: "托管" };
    const calls = installFetch({ instances: { managed: worker, other: { base_url: "https://external.test", management_key: "external" } } });
    renderPage(undefined, true);
    await user.click(await screen.findByRole("button", { name: "管理实例" }));
    expect(await screen.findByDisplayValue("managed")).toBeDisabled();
    expect(screen.getByDisplayValue(worker.base_url)).toBeDisabled();
    expect(screen.getByDisplayValue("external")).toBeEnabled();
    expect(screen.getAllByRole("button", { name: "移除" })).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
      config_revision: "rev-1", instances: { managed: { ...worker, collect_usage: false },
        other: { label: "", base_url: "https://external.test", management_key: "external", collect_usage: false } },
    }));
  });

  it("连接失败仍可启动托管进程，停止须确认；本机操作禁用时不允许启动", async () => {
    const user = userEvent.setup();
    const snapshot = (worker: unknown) => ({ ...report, instances: [report.instances[0], { ...report.instances[1], worker }] });
    const calls = installFetch({ reports: [snapshot({ state: "failed", error: "进程异常退出" }), snapshot({ state: "running", pid: 8317 }), snapshot({ state: "disabled" })] });
    renderPage(undefined, true);
    expect(await screen.findByText("进程异常退出")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "启动" }));
    expect(await screen.findByText("PID 8317")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "停止" }));
    const stop = await screen.findByRole("button", { name: "确认停止" });
    expect(calls.filter((c) => c.method === "POST")).toEqual([{ method: "POST", path: "/api/cpa-instances/cpa-broken/worker/start", body: null }]);
    await user.click(stop);
    expect(await screen.findByText(/停止实例 cpa-broken 失败/)).toBeVisible();
    expect(await screen.findByText("控制已禁用")).toBeVisible();
    for (const name of ["启动", "停止", "重启"]) expect(screen.getByRole("button", { name })).toBeDisabled();
  });

  it("用量采集默认关，首次开启须确认移除事件，保存时保留既有采集配置", async () => {
    const user = userEvent.setup();
    const calls = installFetch({ instances: {
      first: { base_url: "https://a.test" }, second: { base_url: "https://b.test", collect_usage: true },
    } });
    renderPage(undefined, true);
    await user.click(await screen.findByRole("button", { name: "管理实例" }));
    const toggles = await screen.findAllByRole("switch", { name: "逐账号用量采集" });
    expect(toggles[0]).not.toBeChecked();
    expect(toggles[1]).toBeChecked();
    await user.click(toggles[0]);
    await user.click(screen.getByRole("button", { name: "保存" }));
    expect(await screen.findByText(/实例 first 的用量事件读取后会从 CPA 队列移除/)).toBeVisible();
    expect(calls.some((c) => c.method === "PUT")).toBe(false);
    await user.click(screen.getByRole("button", { name: "开启并保存" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toMatchObject({
      config_revision: "rev-1", instances: { first: { collect_usage: true }, second: { collect_usage: true } },
    }));
  });

  it("生图是最新请求时仍显示文本与生图两档，按各自周期计时；模型副本和图片不重复计入池", async () => {
    const data = structuredClone(report);
    const now = Date.now();
    const observed_at = new Date(now - 60_000).toISOString();
    const text = { key: "codex/primary", label: "5 小时", resource: "text", window_minutes: 300, remaining: 0.5, observed_at,
      reset_at: new Date(now + 1_200_000).toISOString(), forecast: { status: "idle", capacity: { status: "estimated", remaining_tokens: 1_000_000 } } };
    const image = { ...text, resource: "image", label: "24 小时", window_minutes: 1440, remaining: 0.7,
      reset_at: new Date(now + 7_200_000).toISOString(), image_quota: { requests: 4, images: 6, partial: true, remaining_images: 35,
        total_images: 50, per_image: 0.02, historical_per_image: 0.019, cycles: 3, confidence: "medium" } };
    const usage = { requests: 5, failed: 0, usage: [], image_requests: 4, images: 6 };
    Object.assign(data.instances[0].accounts[0], { windows: [image], display_windows: [text, image],
      model_quotas: { first: { windows: [text] }, second: { windows: [image] } }, usage_today: usage,
      usage_month: { ...usage, image_requests: 5, unknown_image_requests: 1 } });
    Object.assign(data.instances[0].accounts[1], { display_windows: [{ ...image, window_minutes: 300 }],
      usage_today: { ...usage, image_requests: 1, images: undefined, unknown_image_requests: 1 },
      usage_month: { ...usage, image_requests: 1, images: 0 } });
    installFetch({ report: data });
    renderPage();
    const card = within((await screen.findByText("codex-main.json")).closest("article")!);
    expect(card.getAllByRole("meter")).toHaveLength(2);
    expect(card.getByText("文本额度")).toBeVisible();
    expect(card.getByText("生图额度")).toBeVisible();
    expect(card.getByText("20 分钟后重置")).toBeVisible();
    expect(card.getByText("2 小时 0 分钟后重置")).toBeVisible();
    expect(card.getByText("本周期观测到 4 次生图请求 · 已知 6 张")).toBeVisible();
    expect(card.getByText("仅覆盖本周期部分用量")).toBeVisible();
    expect(card.getByText("预计剩余约 35 张")).toBeVisible();
    expect(card.getAllByText(/预计剩余 1M Token/)).toHaveLength(1);
    fireEvent.click(card.getByText("生图估算依据 · 可信度中"));
    expect(card.getByText("每张约消耗 2 个百分点")).toBeVisible();
    expect(card.getByText("历史每张约消耗 1.9 个百分点（3 个周期）")).toBeVisible();
    const second = within(screen.getByText("claude-team.json").closest("article")!);
    fireEvent.click(second.getByText("账号用量 · 今日 / 本月"));
    expect(second.getByText("1 次生图请求 · 张数未知")).toBeVisible();
    expect(second.getByText("1 次生图请求 · 已知 0 张")).toBeVisible();
    cleanup();
    renderPage(undefined, true);
    fireEvent.click(await screen.findByText(/账号池用量与容量/));
    expect(screen.getByText("5 次生图请求 · 已知 6 张 · 1 次张数未知")).toBeVisible();
    expect(screen.getByText(/5 小时预计剩余 1M Token .*覆盖 1\/2 个账号/)).toBeVisible();
  });

  it("生图读数陈旧或周期已过时不展示张数预测，仍保留已观测的事实", async () => {
    const data = structuredClone(report);
    const now = Date.now();
    const image = { resource: "image", label: "24 小时", remaining: 0.7, observed_at: new Date(now).toISOString(),
      image_quota: { requests: 1, images: 2, total_images: 50, remaining_images: 35, per_image: 0.02 } };
    Object.assign(data.instances[0].accounts[0], { display_windows: [
      { ...image, observed_at: new Date(now - 660_000).toISOString() },
      { ...image, reset_at: new Date(now - 60_000).toISOString() },
    ] });
    installFetch({ report: data });
    renderPage();
    expect(await screen.findAllByText("数据已过期，暂停预测")).toHaveLength(2);
    expect(screen.getAllByText("上次观测：1 次生图请求 · 已知 2 张")).toHaveLength(2);
    expect(screen.queryByText(/预计剩余约 35 张|生图估算依据/)).toBeNull();
  });

  it("账号与池按请求计价，保留失败请求的已知消耗，缺价与缺用量分开提示", async () => {
    const data = structuredClone(report);
    const row = { upstream_model_id: "a", prompt_tokens: 255, completion_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, requests: 1 };
    const missing = { ...row, prompt_tokens: 0, incomplete: true, failed: true };
    const usage = [
      { ...row, prompt_tokens: 1_000_000, requests: 185 },
      { ...row, upstream_model_id: "b", completion_tokens: 1_000_000, prompt_tokens: 0, failed: true },
      { ...row, upstream_model_id: "unpriced-image", requests: 2 }, missing,
    ];
    Object.assign(data.instances[0].accounts[0], {
      usage_today: { requests: 189, failed: 2, usage, incomplete: true, missing_requests: 1 },
      usage_month: { requests: 1, failed: 1, usage: [missing], incomplete: true, missing_requests: 1 },
    });
    Object.assign(data.instances[0].accounts[1], { usage_today: { requests: 1, failed: 0, usage: [row] } });
    installFetch({ report: data });
    renderPage();
    const summaries = await screen.findAllByText("账号用量 · 今日 / 本月");
    fireEvent.click(summaries[0]);
    fireEvent.click(summaries[1]);
    const first = within(summaries[0].parentElement!);
    expect(await first.findByText(/等效 ≥ \$7\.00/)).toBeVisible();
    expect(first.getByText("已计价 186 / 189 次（含失败 1 次）")).toBeVisible();
    expect(first.getByText("缺少单价：unpriced-image")).toBeVisible();
    expect(first.getAllByText(/用量缺失 1 次/)).toHaveLength(2);
    expect(first.getByText("Token 未知 · 等效 —")).toBeVisible();
    expect(within(summaries[1].parentElement!).getByText(/等效 \$0\.00051/)).toBeVisible();
    cleanup();
    renderPage(undefined, true);
    fireEvent.click(await screen.findByText(/账号池用量与容量/));
    expect(await screen.findByText("已计价 187 / 190 次（含失败 1 次）")).toBeVisible();
    expect(screen.getByText(/等效 ≥ \$7\.00/)).toBeVisible();
  });

  it("初估和沿用值仅展示于账号，不计入池；不足时给出剩余门槛", async () => {
    const data = structuredClone(report);
    const cap = { status: "estimated", remaining_tokens: 500_000, total_tokens: 1_000_000 };
    const window = { window_minutes: 300, remaining: 0.5, label: "5 小时" };
    Object.assign(data.instances[0].accounts[0], { windows: [
      { ...window, forecast: { status: "warming", capacity: { ...cap, provisional: true } } },
      { ...window, window_minutes: 10080, label: "7 天", forecast: { status: "idle", capacity: { ...cap, retained: true, estimated_at: report.fetched_at } } },
      { ...window, forecast: { status: "idle", capacity: { status: "insufficient", reason: "drop", drop: 0.01, required_drop: 0.03 } } },
    ] });
    Object.assign(data.instances[0].accounts[1], { windows: [{ ...window, label: "主窗口", forecast: { status: "idle", capacity: cap } }] });
    installFetch({ report: data });
    renderPage();
    expect(await screen.findByText(/初估 · 低可信度/)).toBeVisible();
    expect(screen.getByText(/沿用本周期/)).toHaveTextContent(formatDateTime(report.fetched_at));
    expect(screen.getByText(/还需下降 2 个百分点/)).toBeVisible();
    cleanup();
    renderPage(undefined, true);
    fireEvent.click(await screen.findByText(/账号池用量与容量/));
    expect(screen.getByText(/5 小时预计剩余 .*覆盖 1\/2 个账号/)).toBeVisible();
    expect(screen.queryByText(/7 天预计剩余/)).toBeNull();
  });

  it("账号池分窗汇总且不重复计入，旧版缺失标记保留已知金额，展示历史误差和利用率", async () => {
    const data = structuredClone(report);
    const pool = data.instances[0];
    const usage = [{ upstream_model_id: "a", prompt_tokens: 1_000_000, completion_tokens: 0, cache_read_input_tokens: 500_000, cache_creation_input_tokens: 250_000 }];
    const capacity = { status: "estimated", remaining_tokens: 2_500_000, drop: 0.2, usage };
    const analysis = { typical_tokens: 5_000_000, cycles: 4, confidence: "medium", backtests: 6, mae: 0.034, utilization: 0.92, utilization_cycles: 3 };
    const five = { label: "5 小时", remaining: 0.5, forecast: { status: "sustainable", capacity, analysis } };
    const week = { window: "weekly", remaining: 0.2, forecast: { status: "early", capacity: { ...capacity, remaining_tokens: 1_000_000 } } };
    Object.assign(pool, { usage_status: "active" });
    Object.assign(pool.accounts[0], { windows: [five, week], usage_today: { requests: 3, failed: 1, usage } });
    Object.assign(pool.accounts[1], { windows: [five, five], usage_today: { requests: 4, failed: 0, usage }, usage_month: { requests: 5, failed: 0, usage, incomplete: true } });
    installFetch({ report: data });
    renderPage(undefined, true);
    const summary = await screen.findByText("账号池用量与容量 · 采集中");
    fireEvent.click(summary);
    const details = within(summary.parentElement!);
    expect(await details.findByText("5 小时预计剩余 2.5M Token · 等效 $5.00 · 覆盖 1/2 个账号")).toBeVisible();
    expect(details.getByText("7 天预计剩余 1M Token · 等效 $2.00 · 覆盖 1/2 个账号")).toBeVisible();
    expect(details.getByText("请求 7 次 · 失败 1 次")).toBeVisible();
    expect(details.getByText("2M Token · 等效 $4.00")).toBeVisible();
    expect(details.getByText("1M Token · 等效 ≥ $2.00")).toBeVisible();
    expect(details.getByText("缓存读 1M · 写 500K Token")).toBeVisible();
    cleanup();
    renderPage();
    const history = (await screen.findAllByText("历史分析 · 可信度中"))[0];
    fireEvent.click(history);
    expect(history.parentElement).toHaveTextContent("30 分钟预测平均绝对误差 3.4 个百分点（6 次回测）");
    expect(history.parentElement).toHaveTextContent("额度利用率 92%（3 个周期）");
  });

  it("按实际模型和缓存计价反推整窗，部分缺价保留 Token、不显示部分金额", async () => {
    const cached = currentIndex() != null;
    const data = structuredClone(report);
    const usage = [
      { upstream_model_id: "vendor/a", prompt_tokens: 1_000_000, cache_read_input_tokens: 500_000, cache_creation_input_tokens: 250_000, completion_tokens: 0 },
      { upstream_model_id: "b", prompt_tokens: 0, completion_tokens: 1_000_000, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 },
    ];
    const capacity = { status: "estimated", requests: 30, drop: 0.2, total_tokens: 10_000_000, remaining_tokens: 5_000_000, usage };
    Object.assign(data.subscriptions[0].windows[0], { forecast: { status: "sustainable", capacity } });
    Object.assign(data.instances[0].accounts[1].windows[0], { forecast: { status: "unknown", capacity: {
      ...capacity, remaining_tokens: 1_500_000, usage: [usage[0], { ...usage[1], upstream_model_id: "missing" }],
    } } });
    Object.assign(data.instances[0].accounts[0].windows[0], { reset_at: null, forecast: { status: "warming", capacity: { status: "ambiguous" } } });
    const calls = installFetch({ report: data });
    renderPage();
    const summary = await screen.findByText("预计剩余 5M Token · 等效 $17.50");
    fireEvent.click(summary);
    expect(screen.getByText("整窗约 10M Token · 等效 $35.00")).toBeVisible();
    expect(within(summary.parentElement!).getByText("30 次请求 · 额度下降 20 个百分点")).toBeVisible();
    const partial = screen.getByText("预计剩余 1.5M Token");
    expect(partial.parentElement).not.toHaveTextContent("$");
    expect(partial.parentElement).toHaveTextContent("不估算金额");
    expect(screen.getByText("容量暂不可估：无法确定请求归属")).toBeVisible();
    expect(calls.filter(({ path }) => path === "/ui/pricing.json")).toHaveLength(cached ? 0 : 1);
  });

  it("CPA 和直接订阅按百分点展示预测，样本不足仍可显示预算，过期不显示旧速度", async () => {
    const data = structuredClone(report);
    const now = Date.now();
    const exhaustAt = new Date(now + 1_200_000).toISOString();
    Object.assign(data.instances[0].accounts[0].windows[0], { reset_at: new Date(now + 3_600_000).toISOString(), forecast: {
      status: "early", rate_per_hour: 0.12, budget_per_hour: 0.04, exhaust_at: exhaustAt,
      trend: [{ at: new Date(now - 1_800_000).toISOString(), remaining: 0.1 }, { at: new Date(now).toISOString(), remaining: 0.04 }],
    } });
    Object.assign(data.instances[0].accounts[1].windows[0], { forecast: { status: "early", exhaust_at: new Date(now - 60_000).toISOString(), rate_per_hour: 0.99 } });
    Object.assign(data.subscriptions[0].windows[0], { forecast: { status: "warming", budget_per_hour: 0.00001 } });
    installFetch({ report: data });
    renderPage();
    expect(await screen.findByText(`预计 ${formatDateTime(exhaustAt)} 耗尽`)).toBeInTheDocument();
    expect(screen.getByText("消耗 12 · 预算 4 个百分点/小时")).toBeInTheDocument();
    expect(screen.getByRole("img", { name: /剩余额度趋势：.*10\.0% → .*4\.0%/ })).toBeInTheDocument();
    expect(screen.getByText("预算 <0.01 个百分点/小时")).toBeInTheDocument();
    expect(screen.getByText("数据已过期，暂停预测")).toBeInTheDocument();
    expect(screen.queryByText(/消耗 99/)).not.toBeInTheDocument();
  });

  it("额度显示剩余比例，并在 5% / 20% 处标出 critical / warn", async () => {
    installFetch();
    renderPage();
    const meters = await screen.findAllByRole("meter");
    expect(meters.map((meter) => meter.getAttribute("aria-valuenow"))).toEqual(expect.arrayContaining(["0.04", "0.15", "0.5"]));
    const critical = screen.getByText("5 小时 剩余额度").closest("[data-tone]");
    const warning = screen.getByText("每周 剩余额度").closest("[data-tone]");
    expect(critical?.getAttribute("data-tone")).toBe("critical");
    expect(warning?.getAttribute("data-tone")).toBe("warn");
  });

  it("额度卡的倒计时只出现一次，授权与项目收在诊断信息里", async () => {
    installFetch();
    renderPage();
    const codexCard = (await screen.findByText("codex-main.json")).closest("article") as HTMLElement;
    // 有 reset_at 的窗口显示倒计时（“N 天后重置”或“即将重置”），没有的窗口回落到来源说明。
    expect(within(codexCard).getAllByText(/后重置|即将重置/)).toHaveLength(1);
    const claudeCard = screen.getByText("claude-team.json").closest("article") as HTMLElement;
    expect(within(claudeCard).getAllByText("现场查询")).toHaveLength(1);
    // 授权类型与项目不再占据首屏徽标，收进默认折叠的诊断信息。
    expect(within(codexCard).getByText("诊断信息")).toBeInTheDocument();
    expect(within(codexCard).getByText(/授权类型：oauth/)).toBeInTheDocument();
    expect(within(codexCard).getByText(/项目：aicode-consumers/)).toBeInTheDocument();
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
      // 首次加载走正常请求；此后只有 60 秒周期会再发一次。
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      expect(reads()).toBe(1);
      // 页头如实写清节奏（不用 find* 等待，避免假时钟被 waitFor 自动推进）。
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

      // 读数还新鲜：来回切标签页不发请求。
      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(reads()).toBe(1);

      // 超过 30 秒（但未到 60 秒周期）后切回：补刷一次。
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

  it("60 秒自动刷新不打断搜索、筛选与「管理实例」里正在编辑的内容", async () => {
    vi.useFakeTimers();
    try {
      installFetch();
      renderPage(undefined, true);
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });

      const search = screen.getByLabelText("搜索账号、邮箱、供应商或项目");
      fireEvent.change(search, { target: { value: "codex" } });
      fireEvent.click(screen.getByRole("radio", { name: /可用/ }));
      expect(screen.getByText(/显示 1 \/ 2 个账号/)).toBeInTheDocument();

      // 「管理实例」弹层里正在编辑的内容也不能被后台刷新冲掉。
      fireEvent.click(screen.getByRole("button", { name: "管理实例" }));
      await act(async () => { await vi.advanceTimersByTimeAsync(0); });
      const dialog = screen.getByRole("dialog", { name: "管理 CPA 实例" });
      fireEvent.click(within(dialog).getByRole("button", { name: "添加实例" }));
      const idInput = within(dialog).getByLabelText("实例 ID");
      fireEvent.change(idInput, { target: { value: "cpa-new" } });

      await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });

      // 后台刷新只换读数：搜索词、筛选结果与弹层里的草稿都还在。
      expect(search).toHaveValue("codex");
      expect(screen.getByText(/显示 1 \/ 2 个账号/)).toBeInTheDocument();
      expect(within(dialog).getByLabelText("实例 ID")).toHaveValue("cpa-new");
    } finally {
      cleanup();
      vi.useRealTimers();
    }
  });

  it("保存管理实例后同时失效 settings，刷新实例删除后的策略徽标", async () => {
    const user = userEvent.setup();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const invalidate = vi.spyOn(client, "invalidateQueries");
    installFetch({ settings: { config_revision: "rev-1", settings: {} } });
    renderPage(client, true);

    await user.click(await screen.findByRole("button", { name: "管理实例" }));
    const dialog = await screen.findByRole("dialog", { name: "管理 CPA 实例" });
    await user.click(within(dialog).getByRole("button", { name: "保存" }));

    await waitFor(() => expect(
      invalidate.mock.calls.some(([arg]) => (
        JSON.stringify((arg as { queryKey?: unknown } | undefined)?.queryKey) === JSON.stringify(queryKeys.settings())
      )),
    ).toBe(true));
  });

  it("重置卡 404 时整个入口隐藏", async () => {
    const user = userEvent.setup();
    installFetch({ resetStatus: 404 });
    renderPage();
    await screen.findByText("codex-main.json");
    await user.click(screen.getAllByRole("button", { name: "查看重置卡" })[0]);
    await waitFor(() => expect(screen.queryByRole("button", { name: "查看重置卡" })).not.toBeInTheDocument());
  });

  it("使用重置卡必须经过危险确认，默认不带 credit_id（服务端选最快过期）", async () => {
    const user = userEvent.setup();
    const calls = installFetch();
    renderPage();
    await screen.findByText("codex-main.json");
    await user.click(screen.getAllByRole("button", { name: "查看重置卡" })[0]);
    await screen.findByText(/可用 2 次重置/);
    const card = screen.getByText("codex-main.json").closest("article") as HTMLElement;
    await user.click(within(card).getByRole("button", { name: "使用一张" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/默认使用最快过期的一张/)).toBeInTheDocument();
    expect(calls.filter((call) => call.path === "/api/cpa-reset-credits/use")).toHaveLength(0);
    await user.click(within(dialog).getByRole("button", { name: "使用一张" }));
    await waitFor(() => expect(calls.filter((call) => call.path === "/api/cpa-reset-credits/use")).toHaveLength(1));
    const useCall = calls.find((call) => call.path === "/api/cpa-reset-credits/use");
    expect(useCall?.body).toMatchObject({ instance: "cpa-main", auth_index: "0" });
    expect(useCall?.body).not.toHaveProperty("credit_id");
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

    it("订阅冻结显示徽标、原因与自动解冻倒计时，解冻后同时失效账号资源与冻结列表", async () => {
      const user = userEvent.setup();
      const calls = installFetch({ reports: [frozenSubscriptionReport(), clearedSubscriptionReport()] });
      const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
      const invalidate = vi.spyOn(client, "invalidateQueries");
      renderPage(client);

      // 巡检节奏与底限不再铺在页头：首屏只留核心读数，细节按需查看。
      expect(await screen.findByText("冻结 Key")).toBeInTheDocument();

      const panel = (await screen.findByRole("heading", { name: "OpenCode Go" })).closest("section") as HTMLElement;
      expect(within(panel).getByText("额度冻结")).toBeInTheDocument();
      expect(within(panel).getByText("此 Key 已被自动冻结")).toBeInTheDocument();
      expect(within(panel).getByText(subscriptionReason)).toBeInTheDocument();
      expect(within(panel).getByText(/后重置|即将重置|自动解冻/)).toBeInTheDocument();

      await user.click(within(panel).getByRole("button", { name: "解除冻结" }));
      await waitFor(() => expect(
        calls.filter((call) => call.method === "DELETE" && call.path === "/api/quota-freezes/opencode/team"),
      ).toHaveLength(1));
      // 解冻成功后账号资源重新读取一次，冻结横幅随之消失。
      await waitFor(() => expect(calls.filter((call) => call.path === "/api/cpa-accounts")).toHaveLength(2));
      await waitFor(() => expect(screen.queryByText("此 Key 已被自动冻结")).not.toBeInTheDocument());

      // 两个查询都要失效：账号资源（当前活跃）与冻结列表（供应商页共用同一份缓存）。
      const invalidatedKeys = invalidate.mock.calls.map(
        ([arg]) => JSON.stringify((arg as { queryKey?: unknown } | undefined)?.queryKey),
      );
      expect(invalidatedKeys).toEqual(expect.arrayContaining([
        JSON.stringify(queryKeys.cpaAccounts()),
        JSON.stringify(queryKeys.quotaFreezes()),
      ]));
      expect(await screen.findByText(/已解除 opencode · team 的额度冻结/)).toBeInTheDocument();
    });

    it("threshold 冻结显示提前冻结徽标与文案，倒计时仍以自动解冻为准", async () => {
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

      const panel = (await screen.findByRole("heading", { name: "OpenCode Go" })).closest("section") as HTMLElement;
      expect(within(panel).getByText("提前冻结")).toBeInTheDocument();
      expect(within(panel).queryByText("额度冻结")).not.toBeInTheDocument();
      expect(within(panel).getByText("此 Key 已被提前冻结")).toBeInTheDocument();
      // reset_at 更晚，但倒计时必须跟 expires_at 走。
      expect(within(panel).getByText(/2 分钟后自动解冻/)).toBeInTheDocument();
      expect(within(panel).queryByText(/46 分钟/)).not.toBeInTheDocument();
    });

    it("冻结到 expires_at 自动重新拉取账号资源，徽标不需要手动刷新就消失", async () => {
      const expiresAt = new Date(Date.now() + 500).toISOString();
      const calls = installFetch({
        reports: [
          frozenSubscriptionReport({ expires_at: expiresAt }),
          clearedSubscriptionReport(),
        ],
      });
      renderPage();

      expect(await screen.findByText("此 Key 已被自动冻结")).toBeInTheDocument();
      expect(calls.filter((call) => call.path === "/api/cpa-accounts").length).toBeGreaterThanOrEqual(1);

      // 页面每 60 秒自动刷新；这里用很短的到期时间单独验证 expires_at 到点的那次额外
      // refetch，不依赖 60 秒周期，也避免用假时钟冻住 React Query 的调度。
      await waitFor(
        () => expect(calls.filter((call) => call.path === "/api/cpa-accounts")).toHaveLength(2),
        { timeout: 3000 },
      );
      await waitFor(() => expect(screen.queryByText("此 Key 已被自动冻结")).not.toBeInTheDocument());
      expect(screen.queryByText("提前冻结")).not.toBeInTheDocument();
    });

    it("账号低于底限时显示 warn 徽标，实例级横幅说明全部账号低于冻结底限", async () => {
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

      expect(await screen.findByText(
        "实例内全部账号额度均已低于冻结底限，已冻结指向该实例的 1 把 Key",
      )).toBeInTheDocument();
      expect(screen.getAllByText("低于底限")).toHaveLength(2);
      expect(screen.queryByText("额度用尽")).not.toBeInTheDocument();

      const banner = screen.getByText(
        "实例内全部账号额度均已低于冻结底限，已冻结指向该实例的 1 把 Key",
      ).closest('[role="status"]') as HTMLElement;
      expect(within(banner).getByText(/cpa-main · key-a/)).toBeInTheDocument();
      expect(within(banner).getByRole("button", { name: "解冻" })).toBeInTheDocument();
    });

    it("实例策略关闭时隐藏实例联动横幅，但保留账号额度事实徽标", async () => {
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

      // 策略徽标先确认页面已读到 settings；此时联动横幅不能继续宣称 Key 已被冻结。
      expect(await screen.findByText("已关闭自动冻结")).toBeInTheDocument();
      expect(screen.getAllByText("额度用尽")).toHaveLength(2);
      expect(screen.queryByText(/实例内全部账号额度均已用尽/)).not.toBeInTheDocument();
    });

    it("实例内账号全部耗尽时显示联动横幅，逐把解冻并刷新", async () => {
      const user = userEvent.setup();
      const calls = installFetch({ reports: [allExhaustedReport(), clearedSubscriptionReport()] });
      renderPage(undefined, true);

      expect(await screen.findByText(
        "实例内全部账号额度均已用尽，已冻结指向该实例的 2 把 Key",
      )).toBeInTheDocument();
      expect(screen.getByText(/关联 2 个供应商/)).toBeInTheDocument();
      // 账号卡片标出「额度用尽」——这是额度状态，不改配置里的停用/冷却。
      expect(screen.getAllByText("额度用尽")).toHaveLength(2);
      // 冻结计数进指标条（label 唯一：本场景没有订阅冻结徽标）。
      const metric = screen.getByText("冻结 Key").parentElement as HTMLElement;
      expect(within(metric).getByText("2")).toBeInTheDocument();

      const banner = screen.getByText(
        "实例内全部账号额度均已用尽，已冻结指向该实例的 2 把 Key",
      ).closest('[role="alert"]') as HTMLElement;
      const rows = within(banner).getAllByRole("listitem");
      expect(rows).toHaveLength(2);
      expect(within(rows[0]).getByText(/cpa-main · key-a/)).toBeInTheDocument();
      expect(within(rows[1]).getByText(/cpa-main · key-b/)).toBeInTheDocument();
      expect(within(banner).getAllByRole("button", { name: "解冻" })).toHaveLength(2);

      await user.click(within(banner).getAllByRole("button", { name: "解冻" })[0]);
      await waitFor(() => expect(
        calls.filter((call) => call.method === "DELETE" && call.path === "/api/quota-freezes/cpa-main/key-a"),
      ).toHaveLength(1));
      await waitFor(() => expect(screen.queryByText(/实例内全部账号额度均已用尽/)).not.toBeInTheDocument());
    });

    it("顶层 freezes 缺省时用逐条 freeze 字段兜底，计数与徽标一致", async () => {
      installFetch({
        report: {
          ...report,
          guard: { enabled: true, interval_seconds: 60 },
          subscriptions: [frozenSubscription()],
        },
      });
      renderPage();

      const panel = (await screen.findByRole("heading", { name: "OpenCode Go" })).closest("section") as HTMLElement;
      expect(within(panel).getByText("额度冻结")).toBeInTheDocument();
      // 指标条里是同一份计数：不能出现「卡片说冻结、指标说 0」。
      // 首屏指标只剩三项，直接按标题定位到指标条。
      const alertLabel = screen.getByText("额度告警");
      const strip = alertLabel.parentElement?.parentElement as HTMLElement;
      const freezeLabel = within(strip).getByText("冻结 Key");
      expect(within(freezeLabel.parentElement as HTMLElement).getByText("1")).toBeInTheDocument();
    });
  });
});
