import { describe, expect, it } from "vitest";
import {
  buildProviderMediaPatch,
  effectiveMediaSummary,
  effectiveProtocolForOp,
  hasChatMediaAdapter,
  updateTargetMediaField,
} from "./media-adapter";

describe("媒体协议继承与显式 native", () => {
  it("target 覆盖 > provider 默认 > 系统 native，显式 native 可取消继承", () => {
    const provider = { image_generation: "chat_completions", image_edit: "chat_completions", video_generation: "chat_completions", profile: "flow" };
    expect(effectiveProtocolForOp(provider, null, "image_edit")).toEqual({ protocol: "chat_completions", source: "provider" });

    const target = { image_edit: "native" };
    expect(effectiveProtocolForOp(provider, target, "image_edit")).toEqual({ protocol: "native", source: "target" });
    expect(effectiveProtocolForOp(provider, target, "image_generation")).toEqual({ protocol: "chat_completions", source: "provider" });

    const allNativeSummary = effectiveMediaSummary(null, null);
    expect(allNativeSummary.every((item) => item.protocol === "native" && item.source === "default")).toBe(true);
    expect(hasChatMediaAdapter(provider, null)).toBe(true);
    expect(hasChatMediaAdapter(provider, { image_generation: "native", image_edit: "native", video_generation: "native" })).toBe(false);
  });

  it("updateTargetMediaField 清空最后一个覆盖字段时返回 null（显式恢复继承）", () => {
    expect(updateTargetMediaField(undefined, "image_edit", "chat_completions")).toEqual({ image_edit: "chat_completions" });
    expect(updateTargetMediaField({ image_edit: "chat_completions", profile: "flow" }, "image_edit", "")).toEqual({ profile: "flow" });
    expect(updateTargetMediaField({ image_edit: "native" }, "image_edit", "")).toBeNull();
  });

  it("buildProviderMediaPatch 未改不发、清空写 null、显式 native 写字符串", () => {
    const original = { image_generation: "chat_completions", image_edit: "chat_completions", profile: "flow" };
    expect(buildProviderMediaPatch(original, { ...original })).toBeUndefined();
    expect(buildProviderMediaPatch(original, { ...original, image_edit: "native" })).toEqual({ image_edit: "native" });
    expect(buildProviderMediaPatch(original, { image_generation: "chat_completions" })).toEqual({ image_edit: null, profile: null });
  });
});
