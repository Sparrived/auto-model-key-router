// 服务端逐请求计价后再聚合；旧接口无计价结果时，只在已有读数足够时兼容估算。
//
// 三条必须说清楚的语义，否则读数会被误读：
//
//   1. **这是估算，不是账单。** 单价来自公开原厂分组目录，与上游实际计费可能
//      有出入（区域价、合约价、阶梯价、促销）。金额只能用来比较量级与相对开销。
//   2. **金额不落库。** 指标库只存 token 用量（与参照实现一致），成本是现算的派生
//      读数。目录更新后，历史请求的成本会跟着变——单价是外部事实，不是本项目的记账
//      结果，这一点是刻意的。
//   3. **拿不到单价时返回 null，不是 0。** 界面必须显示 "—"，因为 0 会被读成
//      "这次请求免费"，那是最坏的误导。
//
import { readJSON, writeJSON } from "./storage";
import type { Billing, PricingModelEntry } from "./types";

// 单价单位是 **USD / 100 万 token**（与 models.dev 一致）。
const PER_TOKENS = 1e6;

interface Rate {
  input: number;
  output: number;
  cacheRead: number | null;
  cacheWrite: number | null;
}

export interface PriceEntry extends Rate {
  vendor?: string;
  source?: string;
  sourceUrl?: string;
  tiers?: Array<Rate & { above: number; inclusive: boolean }>;
  complex?: boolean;
  imageOutput?: number | null;
  imageInput?: number | null;
  imageCacheRead?: number | null;
  perImage?: number | null;
  perInputImage?: number | null;
  offPeak?: boolean;
  videoSeconds?: Record<string, number>;
}

export interface PriceIndex {
  models: Map<string, PriceEntry>;
  updatedAt: string | null;
  error: string | null;
  source: string | null;
}

export interface PriceDocument {
  version?: number;
  source?: string;
  updated_at?: string;
  error?: string | null;
  models?: Record<string, unknown>;
}

export interface UsageLike {
  billing?: Billing;
  billing_details?: { service_tier?: string };
  prompt_tokens?: number | string | null;
  completion_tokens?: number | string | null;
  cached_tokens?: number | string | null;
  cache_read_input_tokens?: number | string | null;
  cache_creation_input_tokens?: number | string | null;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
}

export interface CostParts {
  input: number;
  cacheRead: number;
  cacheWrite: number;
  output: number;
}

// normalizeCatalog 把服务端载荷转成便于检索的索引；形状不对时返回 null。
//
// 不影响服务端已给出的逐请求金额；无目录时只停用单价展示与本地兼容计算。
export function normalizeCatalog(document: unknown): PriceIndex | null {
  if (!document || typeof document !== "object") return null;
  const doc = document as PriceDocument;
  const models = doc.models;
  if (!models || typeof models !== "object") return null;

  const index = new Map<string, PriceEntry>();
  for (const [id, raw] of Object.entries(models)) {
    if (!raw || typeof raw !== "object") continue;
    const entry = raw as PricingModelEntry;
    const input = finite(entry.input);
    const output = finite(entry.output);
    if (input === null || output === null) continue;
    const tiers = Array.isArray(entry.tiers) ? entry.tiers.flatMap((tier) => {
      if (finite(tier?.above) == null || finite(tier.input) == null || finite(tier.output) == null) return [];
      return [{ above: tier.above, inclusive: tier.inclusive === true, input: tier.input, output: tier.output,
        cacheRead: finite(tier.cache_read), cacheWrite: finite(tier.cache_write) }];
    }) : [];
    index.set(id.trim().toLowerCase(), {
      input,
      output,
      vendor: typeof entry.vendor === "string" ? entry.vendor : undefined,
      source: typeof entry.source === "string" ? entry.source : undefined,
      sourceUrl: typeof entry.source_url === "string" ? entry.source_url : undefined,
      tiers,
      complex: !!(entry.off_peak || entry.video_seconds || (entry.tiers != null && entry.tiers.length !== tiers.length)
        || [entry.image_input, entry.image_output, entry.image_cache_read, entry.per_image, entry.per_input_image].some(v => v != null)),
      imageOutput: finite(entry.image_output), imageInput: finite(entry.image_input), imageCacheRead: finite(entry.image_cache_read),
      perImage: finite(entry.per_image), perInputImage: finite(entry.per_input_image), offPeak: !!entry.off_peak,
      videoSeconds: entry.video_seconds,
      // 缓存价缺失时保持 null：计费要回退到输入价，而不是当成 0（免费）。
      cacheRead: finite(entry.cache_read),
      cacheWrite: finite(entry.cache_write),
    });
  }
  if (!index.size) return null;

  return {
    models: index,
    updatedAt: typeof doc.updated_at === "string" ? doc.updated_at : null,
    // 非 null 表示服务端最近一次刷新失败——价格是旧的，界面应当一起显示。
    error: typeof doc.error === "string" ? doc.error : null,
    source: typeof doc.source === "string" ? doc.source : null,
  };
}

// finite 把数字字段收敛成 number 或 null（NaN / Infinity / 字符串都算缺失）。
function finite(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}

// lookupPrice 按模型名找单价。
//
// 限定厂商后按完整名称匹配，不猜日期、版本和近似型号；地区前缀及别名与后端一致。
export function lookupPrice(index: PriceIndex | null | undefined, modelId: string | null | undefined): PriceEntry | null {
  if (!index || !index.models || !modelId) return null;
  const key = String(modelId).trim().toLowerCase().replace(/^cn:/, "");
  if (!key) return null;

  const slash = key.indexOf("/");
  const tail = key.slice(slash + 1);
  const entry = index.models.get(tail) ?? (/^deepseek-v4\.1-flash(?:-1214)?$/.test(tail) ? index.models.get("deepseek-flash") : null);
  if (slash >= 0) {
    const prefix = key.slice(0, slash);
    const vendor = vendorPrefixes.get(prefix) ?? prefix;
    if (!entry?.vendor || entry.vendor.toLowerCase() !== vendor) return null;
  }
  return entry ?? null;
}

const vendorPrefixes = new Map([["gemini", "google"], ["moonshot", "moonshotai"], ["dashscope", "alibaba"], ["qwen_ai_platform", "alibaba"]]);

function tierFor(entry: PriceEntry, prompt: number) {
  return entry.tiers?.reduce<NonNullable<PriceEntry["tiers"]>[number] | undefined>((chosen, tier) => {
    const reached = prompt > tier.above || (tier.inclusive && prompt === tier.above);
    return reached && tier.above > (chosen?.above ?? 0) ? tier : chosen;
  }, undefined);
}

export function priceSource(entry: PriceEntry) {
  return [entry.vendor, entry.source].filter(Boolean).join(" · ") || "旧版目录";
}

export function rateDescription(entry: PriceEntry, prompt?: number): string {
  const tier = prompt == null ? undefined : tierFor(entry, prompt);
  const rate = tier ?? entry;
  const imageInput = entry.perInputImage == null ? "" : `图片输入 ${formatPrice(entry.perInputImage)} / 张 · `;
  if (entry.perImage != null) return `${imageInput}输出 ${formatPrice(entry.perImage)} / 张`;
  if (entry.videoSeconds) return imageInput + Object.entries(entry.videoSeconds).map(([size, price]) => `${size} ${formatPrice(price)} / 秒`).join(" · ");
  const text = entry.imageOutput != null
    ? `文本输入 ${formatPrice(entry.input)} / 缓存 ${formatPrice(entry.cacheRead)} / 图片输入 ${formatPrice(entry.imageInput)} / 图片缓存 ${formatPrice(entry.imageCacheRead)} / 图片输出 ${formatPrice(entry.imageOutput)}`
    : `输入 ${formatPrice(rate.input)} / 输出 ${formatPrice(rate.output)} / 缓存读 ${formatPrice(rate.cacheRead)} / 写 ${formatPrice(rate.cacheWrite)}`;
  const limits = entry.tiers?.map(t => `${t.inclusive ? "≥" : ">"}${t.above.toLocaleString("en-US")}`).join("、");
  return `标准参考价${tier ? "（长上下文）" : ""} · ${text} USD / 1M Token${limits ? ` · 长上下文阈值 ${limits}` : ""}${entry.offPeak ? " · 分时模型，低峰费率另计" : ""}`;
}

export function isPartial(billing?: Billing | null): boolean {
  return !!billing && (billing.partial || billing.priced_requests < billing.requests);
}

function billedParts(b: Billing): CostParts | null {
  if ([b.input, b.output, b.cache_read, b.cache_write].some(v => finite(v) == null)) return null;
  if (!(b.priced_requests > 0) && !(b.input + b.output + b.cache_read + b.cache_write > 0)) return null;
  return { input: b.input, output: b.output, cacheRead: b.cache_read, cacheWrite: b.cache_write };
}

// estimateCost 计算一次用量的金额（USD）；没有单价时返回 null。
//
// 计费口径：按 token 的**类别**分别计价，而不是把 prompt_tokens 整个按输入价算。
//
//   fresh   = prompt_tokens - 缓存读 - 缓存写   （剩余的"首次输入"）
//   缓存读  × cache_read  （缺失时回退输入价）
//   缓存写  × cache_write （缺失时回退输入价）
//   补全    × output
//
// **不能直接用 uncached_prompt_tokens。** 对 Anthropic，参照实现的
// prompt_tokens = input_tokens + cache_read + cache_creation，而 cached_tokens 取
// cache_read，于是 uncached = input + cache_creation——拿它乘输入价会让缓存写被计费
// 两次（一次按输入价、一次按 cache_write）。按类别相减就没有这个问题。
//
// 缓存读的取法：优先 cache_read_input_tokens，为 0 时退回 cached_tokens
// （OpenAI 走 prompt_tokens_details.cached_tokens，此时前者是 0）。
export function estimateCost(entry: PriceEntry | null | undefined, usage: UsageLike | null | undefined, single = false): number | null {
  const parts = costParts(entry, usage, single);
  if (!parts) return null;
  return parts.input + parts.cacheRead + parts.cacheWrite + parts.output;
}

// costParts 把成本拆成四项（USD）。estimateCost 是它的和。
//
// **四项与总额必须出自同一处算术。** 界面同屏既有"估算成本"合计、又有"成本构成"的四项
// 分解；两处各写一份公式的话，日后改了一处就会让同屏两个数字互相矛盾，而且很难被发现。
// 因此这里只算一次，合计与分解都基于它。
//
// 没有单价或没有用量时返回 null（调用方据此显示 "—"，而不是 $0）。
export function costParts(entry: PriceEntry | null | undefined, usage: UsageLike | null | undefined, single = false): CostParts | null {
  if (!usage) return null;
  if (usage.billing !== undefined) return usage.billing ? billedParts(usage.billing) : null;
  // 无明细时无法拆分分时、媒体和服务层级；绝不将一整组 Token 套进单次请求档位。
  if (!entry || entry.complex || (!single && entry.tiers?.length)) return null;
  if (!["", "default", "standard"].includes(usage.billing_details?.service_tier ?? "")) return null;

  const prompt = count(usage.prompt_tokens);
  const completion = count(usage.completion_tokens);
  const cacheReadField = count(usage.cache_read_input_tokens ?? usage.cache_read_tokens);
  const cacheRead = cacheReadField > 0 ? cacheReadField : count(usage.cached_tokens);
  const cacheWrite = count(usage.cache_creation_input_tokens ?? usage.cache_write_tokens);

  // 缓存写与缓存读不重叠（前者是写入、后者是命中），但都要从 prompt 里扣掉，
  // 剩下的才按输入价计。负数兜到 0：上游字段偶尔自相矛盾，宁可少算也不要出现负成本。
  let fresh = prompt - cacheRead - cacheWrite;
  if (fresh < 0) fresh = 0;

  const rate = tierFor(entry, prompt) ?? entry;
  const inputPrice = rate.input;
  // 缺缓存价时回退到输入价（此时"缓存"与"普通输入"同价，不会凭空变便宜）。
  const readPrice = rate.cacheRead ?? inputPrice;
  const writePrice = rate.cacheWrite ?? inputPrice;

  return {
    input: (fresh * inputPrice) / PER_TOKENS,
    cacheRead: (cacheRead * readPrice) / PER_TOKENS,
    cacheWrite: (cacheWrite * writePrice) / PER_TOKENS,
    output: (completion * rate.output) / PER_TOKENS,
  };
}

// count 把 token 字段收敛成非负整数。
function count(value: number | string | null | undefined): number {
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0) return 0;
  return n;
}

// requestCost 计算一条 /metrics/requests 明细的成本。
//
// 用 upstream_model_id 匹配：model_id 是**本地路由名**（用户自取，如 "gpt-4o"），
// upstream_model_id 才是真正发给上游的模型名，不能用本地路由名补价。
export function requestCost(index: PriceIndex | null | undefined, item: { upstream_model_id?: string | null; model_id?: string | null } & UsageLike | null | undefined): number | null {
  if (!item || (!item.billing && count(item.prompt_tokens) + count(item.completion_tokens) <= 0)) return null;
  const entry = lookupPrice(index, item.upstream_model_id);
  return estimateCost(entry, item, true);
}

// aggregateCost 计算一组聚合 stats 的成本（/metrics 的 models / upstream_models 等）。
//
// 仅在聚合键为上游模型且价格固定时，才能用合计用量兼容旧版响应。
export function aggregateCost(index: PriceIndex | null | undefined, modelId: string | null | undefined, stats: UsageLike | null | undefined): number | null {
  if (!stats || (!stats.billing && count(stats.prompt_tokens) + count(stats.completion_tokens) <= 0)) return null;
  const entry = lookupPrice(index, modelId);
  return estimateCost(entry, stats);
}

// sumCost 把 {键: stats} 里的成本加总。
//
// 返回 {total, priced, total_count}：
//   - total 是已计价部分的金额；
//   - priced 是匹配到单价的条目数；
//   - total_count 是全部条目数。
// 界面上必须能区分"总共 3 项、其中 1 项有价"，否则合计会被误读成全量。
export function sumCost(
  index: PriceIndex | null | undefined,
  entries: Record<string, UsageLike> | null | undefined,
  keyOf: (key: string) => string = (key) => key,
): { total: number; priced: number; total_count: number; partial: boolean } {
  let total = 0;
  let priced = 0;
  let totalCount = 0;
  let partial = false;
  for (const [key, stats] of Object.entries(entries || {})) {
    totalCount += 1;
    const cost = aggregateCost(index, keyOf(key), stats);
    partial ||= isPartial(stats.billing);
    if (cost === null) continue;
    priced += 1;
    total += cost;
  }
  return { total, priced, total_count: totalCount, partial: partial || priced < totalCount };
}

export function formatEstimate(value: number | null | undefined, partial = false): string {
  if (value == null || !Number.isFinite(value) || value < 0 || (partial && value === 0)) return "—";
  if (!partial) return formatCost(value);
  return `≥ ${value < 0.0001 ? formatCostExact(value) : formatCost(value)}`;
}

// formatCost 把美元金额渲染成适合界面的短串。
//
// 金额跨度极大：一次请求可能花 $0.0001，一个窗口可能花 $50。分档是为了让每个量级都
// 可读，同时**不用科学计数法**（"1.2e-4" 对运维没有意义）。
export function formatCost(value: number | null | undefined): string {
  if (value === null || value === undefined) return "—";
  const n = Number(value);
  if (!Number.isFinite(n)) return "—";
  if (n === 0) return "$0";
  const abs = Math.abs(n);
  if (abs < 0.0001) return "<$0.0001";
  if (abs < 0.01) return `$${n.toFixed(5)}`;
  if (abs < 1) return `$${n.toFixed(4)}`;
  if (abs < 1000) return `$${n.toFixed(2)}`;
  return `$${compact(n)}`;
}

// formatCostExact 给出完整精度（详情/提示用）。
export function formatCostExact(value: number | null | undefined): string {
  if (value === null || value === undefined) return "—";
  const n = Number(value);
  if (!Number.isFinite(n)) return "—";
  if (n === 0) return "$0";
  // 小额保留 6 位有效数字，避免 0.000123 被截成 0.0001。
  if (Math.abs(n) < 0.01) return `$${n.toPrecision(3)}`;
  return `$${n.toFixed(4)}`;
}

// formatPrice 渲染单价（USD / 1M token）。
export function formatPrice(value: number | null | undefined): string {
  if (value === null || value === undefined) return "—";
  const n = Number(value);
  if (!Number.isFinite(n)) return "—";
  return `$${trimNumber(n)}`;
}

// compact 给大额金额加千分位。
function compact(n: number): string {
  return n.toLocaleString("en-US", { maximumFractionDigits: 2 });
}

// trimNumber 去掉多余小数位。
function trimNumber(n: number): string {
  if (Number.isInteger(n)) return String(n);
  return String(Number(n.toFixed(4)));
}

// —— 目录的加载与缓存 ——

// CACHE_KEY 是 localStorage 里的兜底缓存键。
//
// 服务端已经有缓存与 ETag，这里再存一份是为了**首个渲染**：网络慢或服务刚重启时，
// 界面能先显示上次的价格而不是一片 "—"。目录约 230 KB，localStorage 装得下。
const CACHE_KEY = "amkr.pricing.origin";

// state 是模块级状态：目录在多个页面间共享，只加载一次。
const state: {
  index: PriceIndex | null;
  loadedAt: number | null;
  error: string | null;
  loading: boolean;
  waiters: Array<(index: PriceIndex | null) => void>;
} = {
  index: null,
  loadedAt: null,
  error: null,
  loading: false,
  waiters: [],
};

// currentIndex 返回当前索引（可能为 null）。
export function currentIndex(): PriceIndex | null {
  return state.index;
}

// pricingStatus 报告目录的加载状态，供界面显示新鲜度与告警。
export function pricingStatus(): {
  index: PriceIndex | null;
  loadedAt: number | null;
  error: string | null;
  loading: boolean;
  updatedAt: string | null;
  stale: boolean;
  staleReason: string | null;
} {
  return {
    index: state.index,
    loadedAt: state.loadedAt,
    error: state.error,
    loading: state.loading,
    updatedAt: state.index?.updatedAt || null,
    stale: Boolean(state.index?.error),
    staleReason: state.index?.error || null,
  };
}

// loadPricing 拉取目录（并发调用共享同一次请求）。
//
// 失败**不抛异常**：成本是附加读数，拿不到目录时界面显示 "—" 即可，不该让整个页面
// 报错。失败会保留上一次成功的索引（若内存或 localStorage 里有）。
export async function loadPricing(fetcher: () => Promise<unknown>): Promise<PriceIndex | null> {
  if (state.index && state.loadedAt && Date.now() - state.loadedAt < 5 * 60_000) return state.index;
  if (state.loading) {
    return new Promise<PriceIndex | null>((resolve) => state.waiters.push(resolve));
  }
  state.loading = true;
  try {
    const payload = await fetcher();
    const index = normalizeCatalog(payload);
    if (index) {
      state.index = index;
      state.loadedAt = Date.now();
      state.error = null;
      // 原文保留来源和分档，避免恢复时把复杂价格变成普通基础价。
      writeJSON(CACHE_KEY, payload);
    } else {
      state.error = "价格目录为空或格式不符";
    }
  } catch (error) {
    // 503（目录还在取）也走这里：不是错误状态，只是暂时没有价格。
    state.error = (error as { message?: string } | null)?.message || String(error);
    if (!state.index) state.index = restore();
  } finally {
    state.loading = false;
    const waiters = state.waiters;
    state.waiters = [];
    for (const resolve of waiters) resolve(state.index);
  }
  return state.index;
}

// restore 从 localStorage 恢复上次的索引（失败一律当作没有）。
function restore(): PriceIndex | null {
  const parsed = readJSON<PriceDocument>(CACHE_KEY);
  if (!parsed) return null;
  // 本地缓存只做首屏兜底，仍然要求服务端的形状校验；时间戳标记它是旧数据。
  const index = normalizeCatalog(parsed);
  if (index) index.error = "显示的是本地缓存的旧价格";
  return index;
}

// __setIndexForTest 让探针注入固定目录，不碰网络也不碰 localStorage。
export function __setIndexForTest(index: PriceIndex | null): void {
  state.index = index;
  state.loadedAt = Date.now();
  state.error = null;
}
