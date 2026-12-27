// 概览页验收：成本缺失时不能伪装成 $0、筛选必须传到同一组读数、实时流计数与筛选
// 必须来自真实返回的请求行。测试通过用户可见的控件操作，不读组件内部状态。

import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { __setIndexForTest } from "@/lib/pricing";
import { ConfirmProvider } from "@/components/ui/ConfirmProvider";
import type { FilteredMetricsResponse, RequestItem, StatusMonitorResponse, UsageBreakdownResponse } from "@/lib/types";
import OverviewPage from "./index";

interface Call {
  path: string;
  search: URLSearchParams;
}

const STREAM_ITEMS: RequestItem[] = [
  { id: 1, requests: 1, created_at: "2026-10-24T17:20:00+08:00", model_id: "gpt-4o-mini", provider_id: "openai", key_name: "main", success: true, status_code: 200, stream: true, api_format: "chat/completions", prompt_tokens: 100, completion_tokens: 20, total_tokens: 120, duration_ms: 500, first_token_ms: 120 },
  { id: 2, requests: 1, created_at: "2026-10-24T17:19:00+08:00", model_id: "gpt-4o", provider_id: "openai", key_name: "main", success: true, status_code: 200, stream: false, api_format: "chat/completions", prompt_tokens: 200, completion_tokens: 40, total_tokens: 240, duration_ms: 800, first_token_ms: 300 },
  { id: 3, requests: 1, created_at: "2026-10-24T17:18:00+08:00", model_id: "deepseek-chat", provider_id: "deepseek", key_name: "legacy", success: true, status_code: 200, retried: true, stream: true, api_format: "chat/completions", prompt_tokens: 80, completion_tokens: 10, total_tokens: 90, duration_ms: 400, first_token_ms: 100 },
  { id: 4, requests: 1, created_at: "2026-10-24T17:17:00+08:00", model_id: "deepseek-chat", provider_id: "deepseek", key_name: "legacy", success: false, status_code: 401, stream: false, api_format: "chat/completions", duration_ms: 50, first_token_ms: 0 },
  { id: 5, requests: 1, created_at: "2026-10-24T17:16:00+08:00", model_id: "claude-sonnet-4", provider_id: "anthropic", key_name: "team", success: false, status_code: 500, stream: false, api_format: "messages", duration_ms: 700, first_token_ms: 0 },
];

function stats(overrides: Record<string, unknown> = {}) {
  return {
    requests: 10,
    successes: 9,
    failures: 1,
    prompt_tokens: 1000,
    completion_tokens: 200,
    total_tokens: 1200,
    cached_tokens: 200,
    total_first_token_ms: 2000,
    total_duration_ms: 5000,
    ...overrides,
  };
}

function seriesPoint(started_at: string, overrides: Record<string, unknown> = {}) {
  return { started_at, ended_at: started_at, complete: true, ...stats(overrides) };
}

function mainResponse(): FilteredMetricsResponse {
  return {
    window: { from: "2026-10-24T11:00:00+08:00", to: "2026-10-24T17:00:00+08:00", hours: 6 },
    filters: {},
    snapshot: {
      window: { from: null, to: "2026-10-24T17:00:00+08:00", hours: 6 },
      current_rpm: 12,
      current_tpm: 3456,
      active_requests: 2,
      total: stats(),
      model_requested_models: {
        "gpt-4o-mini": { "gpt-4o-mini": stats({ requests: 8 }) },
        "claude-sonnet-4": { "unified-model": stats({ requests: 2 }) },
      },
    },
    series: { bucket_seconds: 60, points: [seriesPoint("2026-10-24T16:00:00+08:00"), seriesPoint("2026-10-24T16:01:00+08:00")] },
    requests: null,
  } as unknown as FilteredMetricsResponse;
}

function streamResponse(items = STREAM_ITEMS): FilteredMetricsResponse {
  return { ...mainResponse(), requests: { items, next_before_id: null } };
}

function statusResponse(): StatusMonitorResponse {
  return {
    window: { from: "2026-10-24T11:00:00+08:00", to: "2026-10-24T17:00:00+08:00", hours: 6 },
    filters: {},
    group_by: "provider_key",
    bucket_seconds: 60,
    snapshot: { window: { from: null, to: "2026-10-24T17:00:00+08:00", hours: 6 }, total: stats() },
    failure_status_codes: { "401": 5, "500": 3 },
    series: { bucket_seconds: 60, points: [seriesPoint("2026-10-24T16:00:00+08:00")] },
    matrix: {
      group_by: "provider_key",
      rows_truncated: 0,
      rows: [
        { provider_id: "deepseek", upstream_model_id: null, key_name: "legacy", cells: [seriesPoint("2026-10-24T16:00:00+08:00", { requests: 5, successes: 1, failures: 4 })] },
        { provider_id: "openai", upstream_model_id: null, key_name: "main", cells: [seriesPoint("2026-10-24T16:00:00+08:00", { requests: 20, successes: 20, failures: 0 })] },
      ],
    },
  } as unknown as StatusMonitorResponse;
}

function breakdownResponse(): UsageBreakdownResponse {
  return {
    buckets: [{ started_at: "2026-10-24T16:00:00+08:00", complete: true }],
    groups: [
      { key: "gpt-4o-mini", stats: stats({ requests: 8, successes: 8, failures: 0 }), series: { requests: [8] } },
      { key: "claude-sonnet-4", stats: stats({ requests: 2, successes: 1, failures: 1 }), series: { requests: [2] } },
    ],
    other: null,
    total_groups: 2,
  } as unknown as UsageBreakdownResponse;
}

function installFetch(options: { pricing?: boolean; streamItems?: RequestItem[] } = {}): Call[] {
  const calls: Call[] = [];
  const streamItems = options.streamItems ?? STREAM_ITEMS;
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    calls.push({ path: url.pathname, search: url.searchParams });
    if (url.pathname === "/ui/metric-dimensions.json") {
      return json({
        window: { from: null, to: "2026-10-24T17:00:00+08:00", hours: 6 },
        providers: [{ id: "openai", name: "OpenAI", requests: 20 }],
        models: [{ id: "gpt-4o-mini", requests: 8 }],
        requested_models: [], upstream_keys: [], workspaces: [], caller_types: [], access_keys: [],
      });
    }
    if (url.pathname === "/ui/filtered-metrics.json") {
      const limit = Number(url.searchParams.get("limit") || 0);
      const hours = Number(url.searchParams.get("hours") || 0);
      if (limit === 200) return json({ ...streamResponse(streamItems.filter((item) => !item.success)), snapshot: { ...mainResponse().snapshot, total: stats({ requests: 2, successes: 0, failures: 2 }) } });
      if (limit === 40) return json(streamResponse(streamItems));
      if (hours === 1) return json(mainResponse());
      return json(mainResponse());
    }
    if (url.pathname === "/ui/status-monitor.json") return json(statusResponse());
    if (url.pathname === "/ui/key-usage.json") {
      return json({
        window: { from: null, to: "2026-10-24T17:00:00+08:00", hours: 6 },
        upstream_keys: [], access_keys: [], unattributed: stats({ requests: 0 }),
        model_keys: [
          { model_id: "gpt-4o-mini", provider_id: "openai", key_name: "main", stats: stats({ requests: 8 }) },
          { model_id: "claude-sonnet-4", provider_id: "anthropic", key_name: "team", stats: stats({ requests: 2 }) },
        ],
      });
    }
    if (url.pathname === "/ui/usage-breakdown.json") return json(breakdownResponse());
    if (url.pathname === "/ui/pricing.json") {
      if (options.pricing) {
        return json({ version: 1, updated_at: "2026-10-24T00:00:00Z", models: { "gpt-4o-mini": { input: 1, output: 2 } } });
      }
      return json({ detail: "not configured" }, 404);
    }
    if (url.pathname === "/api/providers") return json({ providers: [{ id: "openai", base_url: "https://api.openai.com" }, { id: "anthropic", base_url: "https://api.anthropic.com" }, { id: "deepseek", base_url: "https://api.deepseek.com" }] });
    return json({ detail: "not found" }, 404);
  }));
  return calls;
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  render(<QueryClientProvider client={client}><ConfirmProvider><OverviewPage /></ConfirmProvider></QueryClientProvider>);
  return client;
}

beforeEach(() => {
  cleanup();
  localStorage.clear();
  __setIndexForTest(null);
  window.location.hash = "#/overview";
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.location.hash = "";
});

describe("概览页", () => {
  it("价格目录不可用时估算成本显示 —，不显示 $0", async () => {
    installFetch();
    renderPage();
    expect(await screen.findByText("路由流向")).toBeInTheDocument();
    await waitFor(() => expect(screen.getByText("价格目录尚未就绪")).toBeInTheDocument());
    const tile = screen.getByText("估算成本").parentElement;
    expect(tile).not.toBeNull();
    expect(within(tile as HTMLElement).getByText("—")).toBeInTheDocument();
    expect(screen.queryByText("$0")).not.toBeInTheDocument();
  });

  it("URL 里的筛选条件传到概览所有数据面板", async () => {
    const calls = installFetch();
    window.location.hash = "#/overview?range=6h&provider=openai&model=gpt-4o-mini&outcome=failure";
    renderPage();
    expect(await screen.findByText("路由流向")).toBeInTheDocument();
    await waitFor(() => expect(calls.filter((call) => call.path === "/ui/status-monitor.json").length).toBeGreaterThan(0));
    const panelCalls = calls.filter((call) =>
      ["/ui/filtered-metrics.json", "/ui/status-monitor.json", "/ui/key-usage.json", "/ui/usage-breakdown.json"].includes(call.path),
    );
    expect(panelCalls.length).toBeGreaterThanOrEqual(4);
    for (const call of panelCalls) {
      expect(call.search.get("provider_id")).toBe("openai");
      expect(call.search.get("model_id")).toBe("gpt-4o-mini");
      expect(call.search.get("success")).toBe("false");
    }
  });

  it("概览与请求流共用一次查询，悬停保留旧行，移开显示最新结果", async () => {
    const streamItems = [...STREAM_ITEMS];
    const calls = installFetch({ streamItems });
    const user = userEvent.setup();
    const client = renderPage();
    const list = await screen.findByRole("list", { name: "实时请求流" });
    const mainCalls = () => calls.filter(({ path, search }) =>
      path === "/ui/filtered-metrics.json" && search.get("hours") === "6" && search.get("limit") !== "200",
    );
    expect(mainCalls()).toHaveLength(1);
    await user.hover(list);
    streamItems.pop();
    streamItems[0] = { ...streamItems[0], id: 6, billing_details: { service_tier: "ultrafast" } };
    await act(async () => { await client.refetchQueries({ type: "active" }); });
    expect(mainCalls()).toHaveLength(2);
    expect(within(list).getAllByRole("button")).toHaveLength(5);
    expect(within(list).queryByText("Ultrafast")).toBeNull();
    await user.unhover(list);
    await waitFor(() => expect(within(list).getAllByRole("button")).toHaveLength(4));
    expect(within(list).getByText("Ultrafast")).toBeVisible();
  });

  it("推理和首批正文不计入生成速度，尾部等待只影响全程吞吐", async () => {
    const generation = {
      first_text_ms: 3210, last_text_ms: 8210, text_events: 94,
      reasoning_tokens: 633, non_reasoning_tokens: 391, estimated_first_tokens: 16,
      has_tool_calls: false, other_output: false,
    };
    installFetch({ streamItems: [
      { ...STREAM_ITEMS[0], duration_ms: 8420, first_token_ms: 130, completion_tokens: 1024, total_tokens: 1124, generation },
      { ...STREAM_ITEMS[0], id: 2, duration_ms: 18344, first_token_ms: 18328, completion_tokens: 709, total_tokens: 809,
        generation: { ...generation, first_text_ms: 18328, last_text_ms: 18344, reasoning_tokens: 0, non_reasoning_tokens: 709 } },
      { ...STREAM_ITEMS[0], id: 3, duration_ms: 18344, first_token_ms: 18328, completion_tokens: 709, total_tokens: 809 },
      { ...STREAM_ITEMS[1], id: 4, duration_ms: 3053, first_token_ms: 3053, completion_tokens: 25, total_tokens: 225 },
    ] });
    const user = userEvent.setup();
    renderPage();
    const list = within(await screen.findByRole("list", { name: "实时请求流" }));
    const rows = list.getAllByRole("button");
    expect(rows[0]).toHaveTextContent("生成 ≈75.0 tok/s");
    expect(rows[0]).toHaveTextContent("首字 3.21s");
    expect(rows[1]).toHaveTextContent("样本过短");
    expect(rows[2]).toHaveTextContent("平均 38.7 tok/s");
    expect(rows[3]).toHaveTextContent("平均 8.2 tok/s");
    expect(rows[3]).not.toHaveTextContent("首字");
    await user.click(rows[0]);
    const detail = within(await screen.findByRole("dialog", { name: "请求详情" }));
    for (const [label, value] of [["首包延迟", "130ms"], ["首字延迟", "3.21s"], ["正文跨度", "5.00s"], ["其中推理", "633"], ["非推理输出", "391"], ["生成速度", "≈75.0 tok/s"], ["平均吞吐", "121.6 tok/s"]]) {
      expect(detail.getByText(label).nextElementSibling).toHaveTextContent(value);
    }
  });

  it("纯工具和正文混合流按首末有效输出测速，首字仍只指正文", async () => {
    const generation = {
      first_text_ms: null, last_text_ms: null, text_events: 0,
      first_output_ms: 500, last_output_ms: 2500, output_events: 20,
      reasoning_tokens: 50, non_reasoning_tokens: 100, estimated_first_tokens: 10,
      has_tool_calls: true, other_output: false,
    };
    const base = { ...STREAM_ITEMS[0], duration_ms: 5000, completion_tokens: 150, total_tokens: 250, generation };
    installFetch({ streamItems: [
      base,
      { ...base, id: 2, generation: { ...generation, first_text_ms: 1000, last_text_ms: 1500, text_events: 4 } },
      { ...base, id: 3, generation: { ...generation, last_output_ms: 999 } },
      { ...base, id: 4, generation: { ...generation, estimated_first_tokens: 85 } },
      { ...base, id: 5, generation: { ...generation, reasoning_tokens: null, non_reasoning_tokens: undefined, estimated_first_tokens: null } },
    ] });
    const user = userEvent.setup();
    renderPage();
    const rows = within(await screen.findByRole("list", { name: "实时请求流" })).getAllByRole("button");
    for (const row of rows.slice(0, 2)) {
      expect(row).toHaveTextContent("生成 ≈45.0 tok/s");
      expect(row).toHaveTextContent("首输出 500ms");
    }
    expect(rows[0]).not.toHaveTextContent("首字");
    expect(rows[2]).toHaveTextContent("样本过短");
    expect(rows[3]).toHaveTextContent("样本过短");
    expect(rows[4]).toHaveTextContent("平均 30.0 tok/s");
    await user.click(rows[1]);
    const detail = within(await screen.findByRole("dialog", { name: "请求详情" }));
    expect(detail.getByText("首字延迟").nextElementSibling).toHaveTextContent("1.00s");
    expect(detail.getByText("首输出延迟").nextElementSibling).toHaveTextContent("500ms");
    expect(detail.getByText("输出跨度").nextElementSibling).toHaveTextContent("2.00s · 4 个正文增量 · 16 个工具参数增量");
    expect(detail.getByText("平均吞吐").nextElementSibling).toHaveTextContent("30.0 tok/s");
  });

  it("没有可靠的用量、缺少参数采样的旧工具记录、媒体或失败请求不显示生成速度", async () => {
    const generation = { first_text_ms: 100, last_text_ms: 1100, text_events: 32, reasoning_tokens: 0, non_reasoning_tokens: 100, estimated_first_tokens: 1, has_tool_calls: false, other_output: false };
    const base = { ...STREAM_ITEMS[0], duration_ms: 2000, completion_tokens: 100, total_tokens: 200, generation };
    installFetch({ streamItems: [
      { ...base, generation: { ...generation, reasoning_tokens: null, non_reasoning_tokens: undefined, estimated_first_tokens: null } },
      { ...base, id: 2, generation: { ...generation, has_tool_calls: true } },
      { ...base, id: 3, api_format: "images/generations" },
      { ...base, id: 4, success: false },
      { ...base, id: 5, duration_ms: 0 },
    ] });
    renderPage();
    const list = within(await screen.findByRole("list", { name: "实时请求流" }));
    const rows = list.getAllByRole("button");
    expect(list.queryByText(/生成 ≈/)).toBeNull();
    expect(rows[0]).toHaveTextContent("平均 50.0 tok/s");
    expect(rows[1]).toHaveTextContent("平均 50.0 tok/s");
    for (const row of rows.slice(2)) expect(row).not.toHaveTextContent("tok/s");
  });

  it("托管 Codex 使用本次实发档位，回显 default 仍标 Fast，策略或客户端要求加速不等于实发", async () => {
    const fast = { service_tier_policy: "fast", service_tier: "auto", effective_service_tier: "priority", response_service_tier: "default" } as const;
    installFetch({ streamItems: [
      { ...STREAM_ITEMS[0], billing_details: { service_tier: "default", codex_tier: fast } },
      { ...STREAM_ITEMS[1], billing_details: { codex_tier: { ...fast, service_tier_policy: "follow", effective_service_tier: "ultrafast" } } },
      { ...STREAM_ITEMS[2], billing_details: { service_tier: "priority", codex_tier: { service_tier_policy: "standard", service_tier: "priority" } } },
      { ...STREAM_ITEMS[0], id: 4, billing_details: { codex_tier: { ...fast, effective_service_tier: "default" } } },
    ] });
    const user = userEvent.setup();
    renderPage();
    const list = await screen.findByRole("list", { name: "实时请求流" });
    const rows = within(list).getAllByRole("button");
    expect(rows[0]).toHaveAccessibleName(/实发 Fast/);
    expect(within(rows[1]).getByText("Ultrafast")).toBeVisible();
    for (const row of rows.slice(2)) expect(within(row).queryByText(/^(Fast|Ultrafast)$/)).toBeNull();
    await user.click(within(rows[0]).getByText("Fast"));
    const detail = within(await screen.findByRole("dialog", { name: "请求详情" }));
    for (const [label, value] of [["客户端请求档位", "auto"], ["账号速度策略", "强制 Fast"], ["实际发送档位", "priority"], ["上游返回档位", "default"]]) {
      expect(detail.getByText(label).nextElementSibling).toHaveTextContent(value);
    }
    expect(detail.getByText("生成速度").nextElementSibling).toHaveTextContent("未记录正文时间");
    expect(detail.getByText("平均吞吐").nextElementSibling).toHaveTextContent("40.0 tok/s");
  });

  it("无托管快照的请求只标记上游返回的高速档位，详情保留原始档位", async () => {
    installFetch({ streamItems: [
      { ...STREAM_ITEMS[0], billing_details: { service_tier: "priority" } },
      { ...STREAM_ITEMS[1], billing_details: { service_tier: "ultrafast" } },
      { ...STREAM_ITEMS[2], billing_details: { service_tier: "fast" } },
      { ...STREAM_ITEMS[0], id: 4, service_tier: "ultrafast", billing_details: { service_tier: "default" } },
      { ...STREAM_ITEMS[0], id: 5, service_tier: "priority" },
    ] });
    const user = userEvent.setup();
    renderPage();
    const list = await screen.findByRole("list", { name: "实时请求流" });
    const rows = within(list).getAllByRole("button");
    expect(within(rows[0]).getByText("Fast")).toBeVisible();
    expect(rows[0]).toHaveAccessibleName(/Fast/);
    expect(within(rows[1]).getByText("Ultrafast")).toBeVisible();
    expect(within(rows[2]).getByText("Fast")).toBeVisible();
    for (const row of rows.slice(3)) expect(within(row).queryByText(/^(Fast|Ultrafast)$/)).toBeNull();
    await user.click(within(rows[0]).getByText("Fast"));
    const dialog = await screen.findByRole("dialog", { name: "请求详情" });
    expect(within(dialog).getByText("上游返回档位").nextElementSibling).toHaveTextContent("Fast（priority）");
    expect(within(dialog).queryByText("实际发送档位")).not.toBeInTheDocument();
  });

  it("空输出仅依据成功记录的显式标记，保留成功筛选与请求详情", async () => {
    const base = { ...STREAM_ITEMS[0], completion_tokens: 4 };
    installFetch({ streamItems: [
      { ...base, id: 1, empty_output: true, retried: true },
      { ...base, id: 2 },
      { ...base, id: 3, success: false, empty_output: true },
    ] });
    const user = userEvent.setup();
    renderPage();
    const list = await screen.findByRole("list", { name: "实时请求流" });
    expect(within(list).getByText("失败 · HTTP 200")).toBeVisible();
    await user.click(screen.getByRole("radio", { name: "成功 2" }));
    expect(within(list).getByText("成功 · HTTP 200")).toBeVisible();
    expect(within(list).queryByText("失败 · HTTP 200")).toBeNull();
    const label = "成功 · 空输出 · HTTP 200 · 已重试";
    await user.click(within(list).getByText(label));
    const dialog = await screen.findByRole("dialog", { name: "请求详情" });
    expect(within(dialog).getByText(label)).toBeVisible();
  });

  it("实时请求流按返回行计数，失败页签只留下失败行", async () => {
    installFetch();
    const user = userEvent.setup();
    renderPage();
    expect(await screen.findByText("实时请求流")).toBeInTheDocument();
    const list = await screen.findByRole("list", { name: "实时请求流" });
    expect(screen.getByRole("radio", { name: "全部 5" })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "成功 3" })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "失败 2" })).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "重试 1" })).toBeInTheDocument();
    await user.click(screen.getByRole("radio", { name: "失败 2" }));
    await waitFor(() => expect(within(list).getAllByRole("button")).toHaveLength(2));
    expect(screen.getByText("失败 · HTTP 401")).toBeInTheDocument();
    expect(screen.queryByText("成功 · HTTP 200")).not.toBeInTheDocument();
  });

  it.each([
    { label: "CPA 流式显式读为零", stream: true, cacheRead: 0, cached: 41798, compact: "41.8K", exact: "41,798" },
    { label: "CPA 非流式显式读为零", stream: false, cacheRead: 0, cached: 41798, compact: "41.8K", exact: "41,798" },
    { label: "显式读缺失时回退", stream: true, cacheRead: undefined, cached: 41798, compact: "41.8K", exact: "41,798" },
    { label: "正数显式读优先且不叠加", stream: true, cacheRead: 2048, cached: 41798, compact: "2K", exact: "2,048" },
    { label: "真实零值不当作缺失", stream: true, cacheRead: 0, cached: 0, compact: "0", exact: "0" },
    { label: "两字段缺失保留横线", stream: true, cacheRead: undefined, cached: undefined, compact: "-", exact: "-" },
  ])("缓存读在列表、提示和详情一致：$label", async ({ stream, cacheRead, cached, compact, exact }) => {
    const item: RequestItem = {
      id: 152947, requests: 1, created_at: "2026-10-26T10:29:06+08:00",
      model_id: "gemini-cache-qa", provider_id: "cpa", key_name: "qa",
      success: true, status_code: 200, stream, api_format: "chat/completions",
      prompt_tokens: 44068, completion_tokens: 128, total_tokens: 44196,
      cached_tokens: cached, cache_read_input_tokens: cacheRead, cache_creation_input_tokens: 0,
    };
    const original = JSON.parse(JSON.stringify(item));
    installFetch({ streamItems: [item] });
    const user = userEvent.setup();
    renderPage();
    const list = await screen.findByRole("list", { name: "实时请求流" });
    const row = within(list).getByRole("button", { name: /gemini-cache-qa/ });
    // 新行淡入有 220ms 定时更新；等待其结束后再操作，避免把动画异步更新误报为 act 警告。
    await waitFor(() => expect(row.className).not.toContain("amkr-stream-in"));
    const cacheLine = within(row).getByText(`缓存读 ${compact} · 缓存写 0`);
    expect(cacheLine.parentElement?.title.split("\n")).toContain(`缓存读 ${exact}`);
    expect(within(row).getByText(stream ? "流式" : "非流式")).toBeInTheDocument();

    await user.click(row);
    const dialog = await screen.findByRole("dialog", { name: "请求详情" });
    expect(within(dialog).getByText("缓存读 / 写").nextElementSibling?.textContent).toBe(`${exact} / 0`);
    expect(JSON.parse(dialog.querySelector("pre")!.textContent!)).toEqual(original);
    await user.click(within(dialog).getByRole("button", { name: "复制 复制" }));
    expect(JSON.parse(await navigator.clipboard.readText())).toEqual(original);
    await user.click(within(dialog).getByRole("button", { name: "关闭" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "请求详情" })).not.toBeInTheDocument());
  });

  it("驾驶舱拓扑可选中路由并在右侧检查器展示目标与策略切换", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), "http://localhost");
      if (url.pathname === "/ui/metric-dimensions.json") {
        return json({
          window: { from: null, to: "2026-10-24T17:00:00+08:00", hours: 6 },
          providers: [{ id: "openai", name: "OpenAI", requests: 20 }],
          models: [{ id: "gpt-4o-mini", requests: 8 }],
          requested_models: [], upstream_keys: [], workspaces: [], caller_types: [], access_keys: [],
        });
      }
      if (url.pathname === "/ui/filtered-metrics.json") return json(streamResponse(STREAM_ITEMS));
      if (url.pathname === "/ui/status-monitor.json") return json(statusResponse());
      if (url.pathname === "/ui/key-usage.json") {
        return json({
          window: { from: null, to: "2026-10-24T17:00:00+08:00", hours: 6 },
          upstream_keys: [{ provider_id: "openai", key_name: "main", stats: stats({ requests: 8 }) }],
          access_keys: [], unattributed: stats({ requests: 0 }),
          model_keys: [{ model_id: "gpt-4o-mini", provider_id: "openai", key_name: "main", stats: stats({ requests: 8 }) }],
        });
      }
      if (url.pathname === "/ui/usage-breakdown.json") return json(breakdownResponse());
      if (url.pathname === "/ui/pricing.json") return json({ detail: "not configured" }, 404);
      if (url.pathname === "/api/routes") {
        return json({
          config_revision: "rev-1",
          routes: [
            {
              id: "gpt-4o-mini",
              routing_mode: "priority",
              targets: [{ provider: "openai", key: "main", upstream_model: "gpt-4o-mini" }],
            },
          ],
        });
      }
      if (url.pathname === "/api/providers") {
        return json({
          config_revision: "rev-1",
          providers: [
            {
              id: "openai",
              base_url: "https://api.openai.com/v1",
              keys: [{ name: "main", enabled: true }],
            },
          ],
        });
      }
      if (url.pathname === "/api/quota-freezes") return json({ freezes: [] });
      return json({ detail: "not found" }, 404);
    }));

    renderPage();
    expect(await screen.findByText("ROUTE INSPECTOR")).toBeInTheDocument();
    await waitFor(() => expect(screen.getByText("上游目标优先级")).toBeInTheDocument());
    expect(screen.getByRole("radiogroup", { name: "gpt-4o-mini 路由策略" })).toBeInTheDocument();

    // 切换为「流向」视图应可正常切换回 FlowMap
    await user.click(screen.getByRole("radio", { name: "流向" }));
    expect(screen.getByRole("radiogroup", { name: "流向指标" })).toBeInTheDocument();
  });
});
