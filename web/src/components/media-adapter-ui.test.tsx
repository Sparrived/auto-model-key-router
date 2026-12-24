import { afterEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ProviderEditSheet } from "@/pages/providers/provider-sheet";
import { RouteEditSheet } from "@/pages/routing/route-edit-sheet";
import { RouteTraceLookup } from "@/pages/status/route-trace";
import { createFakeBackend, installBackend, renderWithProviders } from "@/pages/providers/test-fixtures";

afterEach(() => {
  vi.unstubAllGlobals();
  window.location.hash = "";
});

describe("媒体协议适配 WebUI", () => {
  it("供应商编辑默认收起、配置图片 Chat 适配与 Flow 预设后保存并持久化展示", async () => {
    const backend = createFakeBackend();
    installBackend(backend);
    const user = userEvent.setup();
    const onSaved = vi.fn();

    renderWithProviders(
      <ProviderEditSheet
        provider={backend.state.providers[0]}
        revision={backend.state.revision}
        onClose={vi.fn()}
        onSaved={onSaved}
        onRefresh={async () => backend.snapshot()}
      />,
    );

    const summary = screen.getByText("媒体协议适配").closest("summary");
    expect(summary).not.toBeNull();
    expect(summary).toHaveAttribute("aria-expanded", "false");
    await user.click(screen.getByText("媒体协议适配"));
    expect(summary).toHaveAttribute("aria-expanded", "true");

    await user.selectOptions(screen.getByLabelText("图片生成媒体协议"), "chat_completions");
    await user.selectOptions(screen.getByLabelText("图片编辑媒体协议"), "chat_completions");
    await user.selectOptions(screen.getByLabelText("媒体参数预设"), "flow");

    expect(screen.getAllByText(/通过适配器提供/).length).toBeGreaterThan(0);
    await user.click(screen.getByRole("button", { name: "保存" }));

    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    const update = backend.calls.find((c) => c.method === "PUT" && c.path === "/api/providers/openai");
    expect(update?.body?.media_adapter).toMatchObject({
      image_generation: "chat_completions",
      image_edit: "chat_completions",
      profile: "flow",
    });
    expect(backend.state.providers[0].media_adapter).toMatchObject({ image_edit: "chat_completions", profile: "flow" });

    // 重新用刷新后的真实 provider 数据打开编辑框：配置已持久化回显。
    renderWithProviders(
      <ProviderEditSheet
        provider={backend.state.providers[0]}
        revision={backend.state.revision}
        onClose={vi.fn()}
        onSaved={vi.fn()}
        onRefresh={async () => backend.snapshot()}
      />,
    );
    expect(screen.getAllByText(/Chat 适配：/).length).toBeGreaterThan(0);
  });

  it("未触碰媒体适配的供应商保存不在请求体中发送 media_adapter", async () => {
    const backend = createFakeBackend();
    installBackend(backend);
    const user = userEvent.setup();

    renderWithProviders(
      <ProviderEditSheet
        provider={backend.state.providers[0]}
        revision={backend.state.revision}
        onClose={vi.fn()}
        onSaved={vi.fn()}
        onRefresh={async () => backend.snapshot()}
      />,
    );
    await user.click(screen.getByRole("button", { name: "保存" }));
    await waitFor(() => {
      expect(backend.calls.some((c) => c.method === "PUT" && c.path === "/api/providers/openai")).toBe(true);
    });
    const update = backend.calls.find((c) => c.method === "PUT" && c.path === "/api/providers/openai");
    expect(update?.body).not.toHaveProperty("media_adapter");
  });

  it("模型目标覆盖显示继承关系、保留额外目标字段，清空覆盖发送显式 null 恢复继承", async () => {
    const backend = createFakeBackend();
    backend.state.providers[0].media_adapter = { image_edit: "chat_completions", profile: "flow" };
    const route = structuredClone(backend.state.routes[0]);
    route.targets[0] = {
      ...route.targets[0],
      name: "custom-slot",
      enabled: true,
      media_adapter: { image_edit: "native" },
    };
    route.targets[1] = { ...route.targets[1], provider: "openai", key: "backup", upstream_model: "gpt-4o-mini" };
    backend.state.routes[0] = route;
    installBackend(backend);
    const user = userEvent.setup();

    renderWithProviders(
      <RouteEditSheet
        route={route}
        providers={backend.state.providers}
        models={[{ id: "gpt-4o-mini", keys: [{ name: "main", enabled: true }] }]}
        kinds={null}
        revision={backend.state.revision}
        loadRoutes={async () => ({ routes: structuredClone(backend.state.routes), config_revision: backend.state.revision })}
        onClose={vi.fn()}
        onSaved={vi.fn()}
      />,
    );

    // 目标 1（索引 0）显式 native，其继承提示显示供应商默认 Chat Completions；目标 2 继承供应商显示适配标记。
    const t0Select = screen.getByLabelText("目标 1 图片编辑媒体协议") as HTMLSelectElement;
    expect(t0Select.value).toBe("native");
    expect(t0Select.options[0].textContent).toContain("继承供应商（当前：Chat Completions）");
    const t1Select = screen.getByLabelText("目标 2 图片编辑媒体协议") as HTMLSelectElement;
    expect(t1Select.value).toBe("");
    expect(t1Select.options[0].textContent).toContain("继承供应商（当前：Chat Completions）");
    expect(screen.getByText("媒体适配")).toBeInTheDocument();

    // 只改上游模型名 -> 原有 media_adapter 与 name 字段不丢。
    const upstreamInput = screen.getByLabelText("openai / main 的上游模型名");
    await user.clear(upstreamInput);
    await user.type(upstreamInput, "vendor-banana-new");
    await user.click(screen.getByRole("button", { name: "保存路由" }));
    await waitFor(() => {
      expect(backend.calls.some((c) => c.method === "PUT" && c.path.startsWith("/api/routes/"))).toBe(true);
    });
    const firstPut = backend.calls.find((c) => c.method === "PUT" && c.path.startsWith("/api/routes/"));
    const firstTargets = firstPut?.body?.targets as Array<Record<string, unknown>>;
    expect(firstTargets[0]).toMatchObject({ upstream_model: "vendor-banana-new", name: "custom-slot", enabled: true, media_adapter: { image_edit: "native" } });

    // 清空目标 1 的显式覆盖 -> 显式 media_adapter: null 发给后端恢复继承，而不是省略被旧值保留。
    await user.selectOptions(screen.getByLabelText("目标 1 图片编辑媒体协议"), "");
    await user.click(screen.getByRole("button", { name: "保存路由" }));
    await waitFor(() => {
      expect(backend.calls.filter((c) => c.method === "PUT" && c.path.startsWith("/api/routes/")).length).toBe(2);
    });
    const puts = backend.calls.filter((c) => c.method === "PUT" && c.path.startsWith("/api/routes/"));
    const secondTargets = puts[1].body?.targets as Array<Record<string, unknown>>;
    expect(secondTargets[0]).toHaveProperty("media_adapter", null);
    expect(secondTargets[1]).not.toHaveProperty("media_adapter");
  });

  it("请求追踪面板展示媒体转换链路与脱敏事件字段", async () => {
    const traceId = "rt_" + "a".repeat(32);
    const traceDoc = {
      schema_version: 1,
      request_id: traceId,
      started_at: "2026-12-23T00:00:00Z",
      finished_at: "2026-12-23T00:00:01Z",
      duration_ms: 1000,
      status: "completed",
      outcome: "success",
      request: { model: "flow-banana-3", route_kind: "direct", stream: false, workspace: "default", caller_type: "access_key" },
      events: [
        {
          seq: 1, offset_ms: 5, kind: "resolve", stage: "request", protocol: "images/edits", reason: "direct",
        },
        {
          seq: 2, offset_ms: 10, kind: "media", stage: "media_adapter", reason: "convert_request", result: "converted",
          protocol: "chat_completions", adapter: "chat_completions", downstream_path: "images/edits", upstream_path: "/v1/chat/completions",
          duration_ms: 2,
        },
        {
          seq: 3, offset_ms: 800, kind: "media", stage: "media_response", reason: "render_response", result: "completed",
          protocol: "chat_completions", adapter: "chat_completions", downstream_path: "images/edits", upstream_path: "/v1/chat/completions",
          upstream_status: 200, duration_ms: 790,
        },
      ],
      final: { http_status: 200, upstream_status: 200, target: null, stream_end: "not_stream" },
      truncated: false,
      omitted_events: 0,
    };
    vi.stubGlobal("fetch", vi.fn(async (input: unknown) => {
      const url = String(input);
      if (url.includes(`/api/route-traces/${traceId}`)) {
        return new Response(JSON.stringify(traceDoc), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200 });
    }));

    const user = userEvent.setup();
    renderWithProviders(<RouteTraceLookup />);
    await user.type(screen.getByLabelText(/请求 ID/), traceId);
    await user.click(screen.getByRole("button", { name: /查看|查询|解释/ }));

    await screen.findByText("媒体协议链路");
    expect(screen.getByText("images/edits → chat_completions adapter → /v1/chat/completions → image response parser → Images API response")).toBeInTheDocument();
  });
});
