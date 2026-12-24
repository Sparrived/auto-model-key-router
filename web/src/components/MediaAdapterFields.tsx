import { useState } from "react";
import { Badge } from "@/components/ui/Badge";
import { Field } from "@/components/ui/Field";
import { Select } from "@/components/ui/Select";
import {
  MEDIA_OPERATIONS,
  MEDIA_OPERATION_LABELS,
  type MediaOperationKey,
  effectiveMediaSummary,
  profileLabel,
  protocolLabel,
  resolveProfile,
  resolveResponseParser,
  resolveVideoTaskMode,
  sourceLabel,
  updateProviderMediaDraftField,
  updateTargetMediaField,
} from "@/lib/media-adapter";
import type { MediaAdapterConfig } from "@/lib/types";

export interface MediaAdapterFieldsProps {
  scope: "provider" | "target";
  value?: MediaAdapterConfig | null;
  providerDefault?: MediaAdapterConfig | null;
  onChange: (next: MediaAdapterConfig | null) => void;
  summaryLabel?: string;
  /** 多实例并排（如每个路由目标一个区块）时用于区分表单 label。 */
  labelPrefix?: string;
}

function strField(value: unknown): string {
  return typeof value === "string" ? value : "";
}

export function MediaAdapterFields({
  scope,
  value,
  providerDefault,
  onChange,
  summaryLabel,
  labelPrefix,
}: MediaAdapterFieldsProps) {
  // 默认收起高级选项：收起时也能在 summary 看到适配标记。
  const [open, setOpen] = useState(false);

  const summary = effectiveMediaSummary(scope === "target" ? providerDefault : value, scope === "target" ? value : null);
  const adaptedLabels = summary.filter((item) => item.viaAdapter).map((item) => item.label);
  const prefix = labelPrefix ? `${labelPrefix} ` : "";

  const changeField = (field: string, nextValue: string) => {
    if (scope === "provider") {
      onChange(updateProviderMediaDraftField(value, field, nextValue));
    } else {
      onChange(updateTargetMediaField(value, field, nextValue));
    }
  };

  const inheritLabelForOp = (op: MediaOperationKey) => {
    if (scope === "target") {
      const inherited = effectiveMediaSummary(providerDefault, null).find((item) => item.op === op)!;
      return `继承供应商（当前：${protocolLabel(inherited.protocol, op)}）`;
    }
    return "默认原生透传";
  };

  const nativeChoiceLabel = (op: MediaOperationKey) =>
    scope === "target" ? (op === "video_generation" ? "原生 Videos（显式禁用继承）" : "原生 Images（显式禁用继承）")
      : op === "video_generation" ? "原生 Videos" : "原生 Images";

  const profileValue = strField(value?.profile);
  const parserValue = strField(value?.response_parser);
  const taskModeValue = strField(value?.video_task_mode);

  return (
    <details open={open} className="rounded-control border border-rule bg-panel px-3 py-2">
      <summary
        className="flex cursor-pointer list-none flex-wrap items-center justify-between gap-2 text-meta font-medium text-ink-2"
        aria-expanded={open}
        onClick={(event) => {
          event.preventDefault();
          setOpen((prev) => !prev);
        }}
      >
        <span>{summaryLabel || (scope === "target" ? "媒体协议覆盖" : "媒体协议适配")}</span>
        <span className="flex flex-wrap items-center gap-1.5">
          {adaptedLabels.length ? (
            <Badge tone="accent">Chat 适配：{adaptedLabels.join("、")}</Badge>
          ) : (
            <Badge tone="neutral">{scope === "target" ? "未新增覆盖" : "原生透传"}</Badge>
          )}
        </span>
      </summary>

      <div className="mt-3 space-y-3">
        <p className="text-meta leading-5 text-ink-3">
          让只支持 Chat Completions 的上游也能按标准 OpenAI 媒体接口调用。留空表示继承（目标 → 供应商 → 系统默认 native）；
          显式选择「原生 Images / 原生 Videos」会覆盖并取消继承到的转换。仅在实际命中该目标的媒体请求上转换，Chat 请求不受影响。
        </p>

        <div className="grid gap-3 sm:grid-cols-3">
          {MEDIA_OPERATIONS.map((op) => (
            <Field
              key={op}
              label={MEDIA_OPERATION_LABELS[op]}
              hint={op === "video_generation" ? "适配为异步本地任务，可用 ?wait=true 同步等待。" : "适配上游仅支持 Chat 时的媒体接口。"}
            >
              <Select
                aria-label={`${prefix}${MEDIA_OPERATION_LABELS[op]}媒体协议`}
                value={strField(value?.[op])}
                onChange={(event) => changeField(op, event.target.value)}
                options={[
                  { value: "", label: inheritLabelForOp(op) },
                  { value: "native", label: nativeChoiceLabel(op) },
                  { value: "chat_completions", label: "Chat Completions" },
                ]}
              />
            </Field>
          ))}
        </div>

        <div className="grid gap-3 sm:grid-cols-3">
          <Field label="参数与响应预设" hint="Flow2API 预设支持其 imageConfig / videoConfig 参数映射与输出格式。">
            <Select
              aria-label={`${prefix}媒体参数预设`}
              value={profileValue === "flow2api" ? "flow" : profileValue}
              onChange={(event) => changeField("profile", event.target.value)}
              options={[
                {
                  value: "",
                  label: scope === "target"
                    ? `继承供应商（当前：${profileLabel(resolveProfile(providerDefault, null))}）`
                    : "系统默认（通用 OpenAI Chat）",
                },
                { value: "openai", label: "通用 OpenAI Chat" },
                { value: "flow", label: "Flow2API" },
              ]}
            />
          </Field>
          <Field label="响应解析" hint="从上游 Chat 回复中提取图片或视频结果，不读取 reasoning_content。">
            <Select
              aria-label={`${prefix}媒体响应解析`}
              value={parserValue}
              onChange={(event) => changeField("response_parser", event.target.value)}
              options={[
                {
                  value: "",
                  label: scope === "target"
                    ? `继承供应商（当前：${resolveResponseParser(providerDefault, null)}）`
                    : "默认 auto（按预设自动）",
                },
                { value: "auto", label: "auto（自动）" },
                { value: "generic", label: "通用解析" },
                { value: "flow", label: "Flow2API 解析" },
              ]}
            />
          </Field>
          <Field label="视频任务模式" hint="对 Chat 适配的视频生成生效；原生视频供应商保持原生任务行为。">
            <Select
              aria-label={`${prefix}视频任务模式`}
              value={taskModeValue}
              onChange={(event) => changeField("video_task_mode", event.target.value)}
              options={[
                {
                  value: "",
                  label: scope === "target"
                    ? `继承供应商（当前：${videoTaskModeLabel(resolveVideoTaskMode(providerDefault, null))}）`
                    : "默认（异步，?wait=true 同步）",
                },
                { value: "default", label: "默认" },
                { value: "sync", label: "同步" },
                { value: "async", label: "异步" },
              ]}
            />
          </Field>
        </div>

        <div className="space-y-1.5 rounded-control bg-sunken p-2.5 text-meta">
          <div className="font-medium text-ink-2">当前生效协议（纯配置检查，不发起上游请求）</div>
          <div className="flex flex-wrap gap-x-4 gap-y-1 text-ink-2">
            {summary.map((item) => (
              <span key={item.op}>
                {item.label}：
                <strong className="font-medium text-ink">{protocolLabel(item.protocol, item.op)}</strong>
                <span className="text-ink-3">
                  （{sourceLabel(item.source)} · {item.viaAdapter ? "通过适配器提供" : "上游原生接口"}）
                </span>
              </span>
            ))}
          </div>
          <p className="text-ink-3">
            模型批量探测仍只检查对话路由与模型列表，不会因本配置自动调用收费生图或生视频接口；参数能力校验在真正生成请求发出前本地完成。
          </p>
        </div>
      </div>
    </details>
  );
}

function videoTaskModeLabel(mode: string): string {
  switch (mode) {
    case "sync":
      return "同步";
    case "async":
      return "异步";
    default:
      return "默认";
  }
}
