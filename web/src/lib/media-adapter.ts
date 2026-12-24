import type { MediaAdapterConfig, MediaProtocol, Provider, RouteEntry } from "./types";

export type MediaOperationKey = "image_generation" | "image_edit" | "video_generation";
export type MediaSource = "target" | "provider" | "default";

export interface EffectiveProtocolItem {
  op: MediaOperationKey;
  label: string;
  protocol: MediaProtocol;
  source: MediaSource;
  viaAdapter: boolean;
}

export const MEDIA_OPERATION_LABELS: Record<MediaOperationKey, string> = {
  image_generation: "图片生成",
  image_edit: "图片编辑",
  video_generation: "视频生成",
};

export const MEDIA_OPERATIONS: MediaOperationKey[] = ["image_generation", "image_edit", "video_generation"];

function nonEmpty(value: unknown): string {
  return typeof value === "string" && value.trim() ? value.trim() : "";
}

function validProtocol(value: string): value is MediaProtocol {
  return value === "native" || value === "chat_completions";
}

export function protocolLabel(protocol: MediaProtocol, op?: MediaOperationKey): string {
  if (protocol === "chat_completions") return "Chat Completions";
  if (op === "video_generation") return "原生 Videos";
  if (op) return "原生 Images";
  return "原生透传";
}

export function effectiveProtocolForOp(
  providerDefault?: MediaAdapterConfig | null,
  targetOverride?: MediaAdapterConfig | null,
  op: MediaOperationKey = "image_generation",
): { protocol: MediaProtocol; source: MediaSource } {
  const fromTarget = nonEmpty(targetOverride?.[op]);
  if (validProtocol(fromTarget)) return { protocol: fromTarget, source: "target" };
  const fromProvider = nonEmpty(providerDefault?.[op]);
  if (validProtocol(fromProvider)) return { protocol: fromProvider, source: "provider" };
  return { protocol: "native", source: "default" };
}

export function effectiveMediaSummary(
  providerDefault?: MediaAdapterConfig | null,
  targetOverride?: MediaAdapterConfig | null,
): EffectiveProtocolItem[] {
  return MEDIA_OPERATIONS.map((op) => {
    const resolved = effectiveProtocolForOp(providerDefault, targetOverride, op);
    return {
      op,
      label: MEDIA_OPERATION_LABELS[op],
      protocol: resolved.protocol,
      source: resolved.source,
      viaAdapter: resolved.protocol === "chat_completions",
    };
  });
}

export function hasChatMediaAdapter(
  providerDefault?: MediaAdapterConfig | null,
  targetOverride?: MediaAdapterConfig | null,
): boolean {
  return effectiveMediaSummary(providerDefault, targetOverride).some((item) => item.viaAdapter);
}

export function routeHasMediaAdapter(route: Pick<RouteEntry, "targets">, providers: Provider[]): boolean {
  return (route.targets || []).some((target) => {
    const providerDefault = providers.find((p) => p.id === target.provider)?.media_adapter;
    return hasChatMediaAdapter(providerDefault, target.media_adapter);
  });
}

export function sourceLabel(source: MediaSource): string {
  switch (source) {
    case "target":
      return "目标覆盖";
    case "provider":
      return "继承供应商";
    default:
      return "系统默认";
  }
}

export function profileLabel(profile: string): string {
  if (profile === "flow" || profile === "flow2api") return "Flow2API";
  return "通用 OpenAI Chat";
}

export function resolveProfile(providerDefault?: MediaAdapterConfig | null, targetOverride?: MediaAdapterConfig | null): string {
  const t = nonEmpty(targetOverride?.profile);
  if (t) return t === "flow2api" ? "flow" : t;
  const p = nonEmpty(providerDefault?.profile);
  if (p) return p === "flow2api" ? "flow" : p;
  return "openai";
}

export function resolveVideoTaskMode(providerDefault?: MediaAdapterConfig | null, targetOverride?: MediaAdapterConfig | null): string {
  const t = nonEmpty(targetOverride?.video_task_mode);
  if (t) return t;
  const p = nonEmpty(providerDefault?.video_task_mode);
  if (p) return p;
  return "default";
}

export function resolveResponseParser(providerDefault?: MediaAdapterConfig | null, targetOverride?: MediaAdapterConfig | null): string {
  const t = nonEmpty(targetOverride?.response_parser);
  if (t) return t;
  const p = nonEmpty(providerDefault?.response_parser);
  if (p) return p;
  return "auto";
}

/** 更新单个目标 media_adapter 字段：空值表示删除该字段（回到继承）；结果全空时返回 null 显式清除目标覆盖。 */
export function updateTargetMediaField(
  current: MediaAdapterConfig | null | undefined,
  field: string,
  nextValue: string,
): MediaAdapterConfig | null {
  const next: Record<string, unknown> = { ...(current || {}) };
  if (!nextValue) delete next[field];
  else next[field] = nextValue;
  return Object.keys(next).length > 0 ? (next as MediaAdapterConfig) : null;
}

/** 更新供应商草稿中的单个字段（草稿内 null 表示保存时清除该字段以恢复继承）。 */
export function updateProviderMediaDraftField(
  current: MediaAdapterConfig | null | undefined,
  field: string,
  nextValue: string,
): MediaAdapterConfig {
  return { ...(current || {}), [field]: nextValue || null };
}

function canonicalDraftJSON(value: MediaAdapterConfig | null | undefined): string {
  const clean: Record<string, unknown> = {};
  for (const key of Object.keys(value || {}).sort()) {
    const v = value?.[key];
    if (v === undefined || v === null || v === "") continue;
    clean[key] = v;
  }
  return JSON.stringify(clean);
}

/**
 * 计算 PUT /api/providers 需要提交的 media_adapter 补丁：
 * 未修改返回 undefined（请求体完全不带 media_adapter 键）；修改过的字段以新值写入，
 * 清空的字段写 null（后端据此删除该字段、恢复继承；全部清空时后端自动删除整块）。
 */
export function buildProviderMediaPatch(
  original: MediaAdapterConfig | null | undefined,
  draft: MediaAdapterConfig | null | undefined,
): MediaAdapterConfig | undefined {
  if (canonicalDraftJSON(original) === canonicalDraftJSON(draft)) return undefined;
  const patch: Record<string, unknown> = {};
  const keys = new Set([...Object.keys(original || {}), ...Object.keys(draft || {})]);
  for (const key of keys) {
    const prev = original?.[key];
    const next = draft?.[key];
    const normPrev = prev === undefined || prev === "" ? null : prev;
    const normNext = next === undefined || next === "" ? null : next;
    if (JSON.stringify(normPrev) !== JSON.stringify(normNext)) {
      patch[key] = normNext;
    }
  }
  return patch as MediaAdapterConfig;
}
