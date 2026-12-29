// 服务端按全量对象保存；只在提交时使用当前草稿，不改写正则或精确例外里的空白。

import type {
  CredentialRedactionSettings,
  RedactionAction,
} from "./types";

export const REDACTION_ACTIONS: { value: RedactionAction; label: string; hint: string }[] = [
  { value: "mask", label: "遮蔽", hint: "命中内容替换为占位符后再发送。" },
  { value: "warn", label: "告警放行", hint: "只记录告警，命中内容按原文发送给上游。" },
  { value: "block", label: "拦截", hint: "命中即拒绝本次请求，不向任何上游发送。" },
  { value: "route", label: "可信路由", hint: "命中时只向显式可信供应商组成的指定模型发送原文，不回退到其他目标。" },
];

// 内置类别：categories 只控制这些项，自定义规则统一归入 custom。
export const REDACTION_CATEGORIES: { value: string; label: string }[] = [
  { value: "managed", label: "受管凭据" },
  { value: "api_key", label: "API Key" },
  { value: "token", label: "令牌" },
  { value: "password", label: "密码" },
  { value: "private_key", label: "私钥" },
];

export const DEFAULT_REDACTION_CATEGORIES: string[] = REDACTION_CATEGORIES.map((item) => item.value);
export function needsTrustedRoute(draft: CredentialRedactionSettings): boolean {
  return draft.action === "route" || Object.values(draft.workspaces).some((entry) => entry.action === "route");
}

/** 遮蔽（含工作空间覆盖）命中后自动还原可见正文与工具参数，工具可能带着真实凭据执行命令或外发。 */
export const MASK_RESTORE_NOTICE = "遮蔽命中后，回复里的可见正文和工具参数会自动还原成真实凭据，工具可能执行带真实凭据的命令或把它们发送到外部。";

/** 全局或任一工作空间覆盖使用遮蔽。 */
export function usesMask(draft: CredentialRedactionSettings): boolean {
  return draft.action === "mask" || Object.values(draft.workspaces).some((entry) => entry.action === "mask");
}

/**
 * 把服务端返回的策略收敛成草稿：逐字段重建，丢弃旧数据里的 restore / restore_mode。
 * 脏检查用 JSON.stringify 比较，键顺序不同会被误判为已修改。
 */
export function normalizeRedaction(value: CredentialRedactionSettings): CredentialRedactionSettings {
  return {
    enabled: value.enabled,
    action: value.action,
    categories: value.categories,
    rules: value.rules,
    exceptions: value.exceptions,
    trusted_providers: value.trusted_providers,
    trusted_model: value.trusted_model,
    workspaces: value.workspaces,
  };
}

export function defaultRedaction(): CredentialRedactionSettings {
  return {
    enabled: false,
    action: "mask",
    categories: [...DEFAULT_REDACTION_CATEGORIES],
    rules: [],
    exceptions: [],
    trusted_providers: [],
    trusted_model: "",
    workspaces: {},
  };
}

export function describeHits(counts?: Record<string, number> | null): string {
  return Object.entries(counts ?? {}).map(([category, n]) => `${redactionCategoryLabel(category)} ${n} 处`).join(" · ");
}

/** 结构化比较：两个已规范化的对象是否有差异。 */
export function isRedactionDirty(a: CredentialRedactionSettings, b: CredentialRedactionSettings): boolean {
  return JSON.stringify(normalizeRedaction(a)) !== JSON.stringify(normalizeRedaction(b));
}

/** 保存前校验：返回需要用户先修正的错误，空数组表示可以提交。 */
export function validateRedaction(draft: CredentialRedactionSettings): string[] {
  const errors: string[] = [];
  if (!draft.categories.length) errors.push("至少保留一个内置类别。");
  if (needsTrustedRoute(draft) && (!draft.trusted_model || !draft.trusted_providers.length)) {
    errors.push("可信路由需要同时指定目标模型和可信供应商。");
  }
  if (draft.exceptions.some((item) => !item.trim())) errors.push("请填写或移除空例外。");
  draft.rules.forEach((rule, index) => {
    if (!rule.name.trim()) errors.push(`第 ${index + 1} 条自定义规则缺少名称。`);
    if (!rule.pattern.trim()) errors.push(`第 ${index + 1} 条自定义规则缺少匹配片段。`);
  });
  return errors;
}

/** 开启可能明文外发的策略时，展示范围并在提交前二次确认。 */
export function redactionWarnings(draft: CredentialRedactionSettings): string[] {
  if (!draft.enabled) return [];
  const warnings: string[] = [];
  const global = REDACTION_ACTIONS.find((item) => item.value === draft.action);
  if (draft.action === "warn" || draft.action === "route") warnings.push(`全局动作「${global?.label}」：${global?.hint}`);

  for (const [workspace, override] of Object.entries(draft.workspaces)) {
    if (override.action !== "warn" && override.action !== "route") continue;
    const item = REDACTION_ACTIONS.find((option) => option.value === override.action);
    warnings.push(`工作空间「${workspace}」覆盖为「${item?.label}」：${item?.hint}`);
  }
  return warnings;
}

/** 类别键的展示名；custom 与未知键原样回落。 */
export function redactionCategoryLabel(value: string): string {
  return REDACTION_CATEGORIES.find((item) => item.value === value)?.label ?? (value === "custom" ? "自定义规则" : value);
}

/** 动作键的展示名；未知动作按原样回落，避免把服务端新动作显示成「未知」。 */
export function redactionActionLabel(value: string | null | undefined): string {
  if (!value) return "";
  return REDACTION_ACTIONS.find((item) => item.value === value)?.label ?? value;
}
