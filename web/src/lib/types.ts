// 与 AMKR 服务通信的数据形状。
//
// 字段以 docs/API.md 为准；本项目不消费、但服务端会返回的字段一律标成可选，
// 避免把"文档没列全"变成类型谎言。聚合类响应的 stats 与 /metrics 的 total 同形。

export interface WindowInfo {
  from: string | null;
  to: string;
  hours: number | null;
}

// 金额是逐请求选定价格档位后汇总的美元，不是单价或 Token。
export interface Billing {
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  priced_requests: number;
  priced_tokens: number;
  requests: number;
  partial: boolean;
}

export interface MetricStats {
  billing?: Billing;
  requests: number;
  successes?: number;
  failures?: number;
  retries?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  total_tokens?: number;
  cached_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  total_duration_ms?: number;
  total_first_token_ms?: number;
  status_codes?: Record<string, number>;
  [key: string]: unknown;
}

export interface HealthResponse {
  status?: string;
  version?: string;
  commit?: string;
  build_time?: string;
  local_auth_enabled?: boolean;
  local_api_key_fingerprint?: string;
  webui_available?: boolean;
  webui_enabled?: boolean;
  webui_mounted?: boolean;
  webui_path?: string;
  base_url?: string;
  [key: string]: unknown;
}

export interface MetricsSnapshot {
  count_semantics?: string;
  window: WindowInfo;
  started_at?: string;
  database_path?: string;
  rate_window_seconds?: number;
  current_rpm?: number;
  current_tpm?: number;
  active_requests?: number;
  total: MetricStats;
  caller_types?: Record<string, MetricStats>;
  models?: Record<string, MetricStats>;
  requested_models?: Record<string, MetricStats>;
  model_requested_models?: Record<string, MetricStats>;
  providers?: Record<string, MetricStats>;
  provider_pools?: Record<string, unknown>;
  upstream_models?: Record<string, MetricStats>;
  access_keys?: Record<string, MetricStats>;
  workspaces?: Record<string, MetricStats>;
  tasks?: Record<string, MetricStats>;
  keys?: Record<string, Record<string, MetricStats>>;
  unattributed?: MetricStats;
  [key: string]: unknown;
}

export interface MetricSeriesPoint extends MetricStats {
  started_at: string;
  ended_at: string;
  complete: boolean;
}

export interface SeriesResponse {
  bucket_seconds: number;
  points: MetricSeriesPoint[];
}

export interface RequestItem extends MetricStats {
  duration_ms?: number | null;
  first_token_ms?: number | null;
  /** 网关按上游增量记录的单次观测。缺少推理细分不等于推理为零。 */
  generation?: {
    first_text_ms: number | null;
    last_text_ms: number | null;
    text_events: number;
    /** 正文和工具参数共用的输出窗口，旧记录没有这三项。 */
    first_output_ms?: number;
    last_output_ms?: number;
    output_events?: number;
    reasoning_tokens: number | null;
    non_reasoning_tokens?: number;
    estimated_first_tokens: number | null;
    has_tool_calls: boolean;
    other_output: boolean;
  };
  billing_details?: {
    service_tier?: string;
    /** 托管 Worker 的本次执行快照，仅展示，不参与价格计算。 */
    codex_tier?: {
      service_tier_policy: CPAServiceTierPolicy;
      service_tier?: string;
      effective_service_tier?: string;
      response_service_tier?: string;
    };
  };
  id: number;
  created_at: string;
  model_id?: string | null;
  requested_model_id?: string | null;
  provider_id?: string | null;
  key_name?: string | null;
  upstream_model_id?: string | null;
  caller_type?: string | null;
  stream?: boolean;
  api_format?: string | null;
  success?: boolean;
  /** 由网关确认协议正常结束且没有业务输出；旧记录缺失时不按 Token 数推断。 */
  empty_output?: boolean;
  status_code?: number | null;
  access_key_id?: string | null;
  access_key_name?: string | null;
  [key: string]: unknown;
}

export interface RequestListResponse {
  items: RequestItem[];
  next_before_id: number | null;
  total_items?: number;
}

export interface LogsResponse {
  lines?: string[];
  /** 服务端返回的日志尾部原文；lines 只用于兼容旧调用方。 */
  text?: string;
  truncated?: boolean;
  path?: string;
  error?: string | null;
  [key: string]: unknown;
}

export interface KeyUsageRow {
  provider_id: string;
  key_name: string;
  stats: MetricStats;
}

export interface ModelKeyUsageRow extends KeyUsageRow {
  model_id: string;
}

export interface AccessKeyUsageRow {
  access_key_id: string;
  access_key_name: string | null;
  stats: MetricStats;
}

export interface KeyUsageResponse {
  count_semantics?: string;
  window: WindowInfo;
  upstream_keys: KeyUsageRow[];
  model_keys: ModelKeyUsageRow[];
  access_keys: AccessKeyUsageRow[];
  unattributed: MetricStats;
}

export interface WorkspaceUsageLink {
  source_layer: number;
  target_layer: number;
  source: string;
  target: string;
  requests: number;
  total_tokens: number;
  [key: string]: unknown;
}

export interface WorkspaceUsageWorkspace {
  name: string;
  stats: MetricStats;
  [key: string]: unknown;
}

export interface WorkspaceUsageResponse {
  count_semantics?: string;
  window: WindowInfo;
  workspaces?: WorkspaceUsageWorkspace[];
  unattributed?: MetricStats;
  layers?: Array<string | { name?: string; label?: string }>;
  links: WorkspaceUsageLink[];
  [key: string]: unknown;
}

export interface MetricFilters {
  providerIds?: string[];
  accessKeyIds?: string[];
  modelIds?: string[];
  upstreamKeys?: Array<{ providerId: string; keyName: string }>;
  workspaces?: string[];
  callerTypes?: string[];
  success?: boolean | null;
}

export interface MetricFilterEcho {
  provider_ids: string[];
  access_key_ids: string[];
  model_ids?: string[];
  upstream_keys?: Array<{ provider_id: string; key_name: string }>;
  workspaces?: string[];
  caller_types?: string[];
  success?: boolean | null;
}

export interface FilteredMetricsResponse {
  count_semantics?: string;
  window: WindowInfo;
  filters: MetricFilterEcho;
  snapshot: MetricsSnapshot;
  series: SeriesResponse;
  requests: RequestListResponse | null;
}

export interface StatusMatrixRow {
  provider_id: string | null;
  upstream_model_id: string | null;
  key_name: string | null;
  cells: MetricSeriesPoint[];
}

export interface StatusMonitorResponse {
  count_semantics?: string;
  window: WindowInfo;
  filters: MetricFilterEcho;
  group_by: string;
  bucket_seconds: number;
  snapshot: MetricsSnapshot;
  failure_status_codes: Record<string, number>;
  series: SeriesResponse;
  matrix: {
    group_by: string;
    rows: StatusMatrixRow[];
    rows_truncated: number;
  };
}

export interface RouteTraceTarget {
  model_id: string | null;
  provider_id: string | null;
  key_name: string | null;
  upstream_model_id: string | null;
}

export interface RouteTraceEvent {
  seq: number;
  offset_ms: number;
  kind: string;
  stage?: string | null;
  reason?: string | null;
  mode?: string | null;
  target?: RouteTraceTarget | null;
  from?: RouteTraceTarget | null;
  to?: RouteTraceTarget | null;
  protocol?: string | null;
  result?: string | null;
  attempt_no?: number | null;
  sent?: boolean | null;
  upstream_status?: number | null;
  http_status?: number | null;
  stream_end?: string | null;
  duration_ms?: number | null;
  adapter?: string | null;
  upstream_path?: string | null;
  downstream_path?: string | null;
  error_stage?: string | null;
  /** kind="redaction" 时按类别统计的命中数（键为类别，如 api_key、custom）。 */
  counts?: Record<string, number> | null;
}

export interface RouteTraceResponse {
  schema_version: 1;
  request_id: string;
  started_at: string;
  finished_at: string | null;
  duration_ms: number | null;
  status: "running" | "completed";
  outcome: "success" | "failed" | "canceled" | null;
  request: {
    model: string | null;
    route_kind: string | null;
    stream: boolean | null;
    caller_type: string | null;
    workspace: string | null;
  };
  events: RouteTraceEvent[];
  final: {
    http_status: number | null;
    upstream_status: number | null;
    target: RouteTraceTarget | null;
    stream_end: string | null;
  };
  truncated: boolean;
  omitted_events: number;
}

export interface PricingModelEntry {
  input: number;
  output: number;
  cache_read?: number | null;
  cache_write?: number | null;
  vendor?: string;
  source?: string;
  source_url?: string;
  tiers?: Array<PricingModelEntry & { above: number; inclusive?: boolean }>;
  image_input?: number;
  image_cache_read?: number;
  image_output?: number;
  per_image?: number;
  per_input_image?: number;
  video_seconds?: Record<string, number>;
  off_peak?: PricingModelEntry;
  priority?: PricingModelEntry;
  batch?: PricingModelEntry;
}

export interface PricingResponse {
  version?: number;
  source?: string;
  updated_at?: string;
  error?: string | null;
  models: Record<string, PricingModelEntry>;
}

export interface ModelKindEntryPayload {
  kinds?: string[];
  primary?: string;
  endpoints?: string[];
  grounds?: unknown[];
}

export interface ModelKindsResponse {
  version?: number;
  source?: string;
  catalog_available?: boolean;
  models: Record<string, ModelKindEntryPayload>;
}

export interface DimensionOption {
  requests: number;
}

export interface IdDimensionOption extends DimensionOption {
  id: string;
}

export interface AccessKeyDimensionOption extends IdDimensionOption {
  name: string | null;
}

export interface UpstreamKeyDimensionOption extends DimensionOption {
  provider_id: string;
  key_name: string;
}

export interface NameDimensionOption extends DimensionOption {
  name: string;
}

export interface MetricDimensionsResponse {
  window: WindowInfo;
  providers: IdDimensionOption[];
  models: IdDimensionOption[];
  requested_models: IdDimensionOption[];
  upstream_keys: UpstreamKeyDimensionOption[];
  access_keys: AccessKeyDimensionOption[];
  workspaces: NameDimensionOption[];
  caller_types: IdDimensionOption[];
}

export type BreakdownKey =
  | string
  | {
      model_id?: string | null;
      requested_model_id?: string | null;
      provider_id?: string | null;
      key_name?: string | null;
      upstream_model_id?: string | null;
      access_key_id?: string | null;
      access_key_name?: string | null;
      workspace?: string | null;
      caller_type?: string | null;
      status_code?: number | null;
      api_format?: string | null;
      [key: string]: unknown;
    };

export interface BreakdownSeries {
  billing?: (Billing | null)[];
  requests: number[];
  successes: number[];
  failures: number[];
  retries: number[];
  prompt_tokens: number[];
  completion_tokens: number[];
  total_tokens: number[];
  cached_tokens: number[];
  duration_ms: number[];
  first_token_ms: number[];
}

export interface BreakdownGroup {
  key: BreakdownKey;
  stats: MetricStats;
  series: BreakdownSeries;
}

export interface BreakdownBucket {
  started_at: string;
  complete: boolean;
}

export interface UsageBreakdownResponse {
  count_semantics?: string;
  window?: WindowInfo;
  group_by?: string;
  rank_by?: string;
  bucket_seconds?: number;
  filters?: MetricFilterEcho;
  buckets: BreakdownBucket[];
  groups: BreakdownGroup[];
  other: BreakdownGroup | null;
  total_groups: number;
}

// —— 配置面 ——

export interface ConfigRevisionResponse {
  config_revision: string;
  [key: string]: unknown;
}

export interface ProviderKeyCapabilities {
  models?: string[];
  route_status?: Record<string, string>;
  errors?: Record<string, string>;
  checked_at?: string | null;
  [key: string]: unknown;
}

export interface ProviderKey {
  name: string;
  enabled?: boolean;
  api_key_fingerprint?: string;
  max_concurrency?: number | null;
  capabilities?: ProviderKeyCapabilities | null;
  [key: string]: unknown;
}

export type MediaProtocol = "native" | "chat_completions";

/** 媒体协议适配配置：未写字段/为 null 表示继承，显式 "native" 表示禁用继承的转换。 */
export interface MediaAdapterConfig {
  image_generation?: string | null;
  image_edit?: string | null;
  video_generation?: string | null;
  profile?: string | null;
  response_parser?: string | null;
  video_task_mode?: string | null;
  fixed_aspect_ratio?: string | null;
  max_n?: number | null;
  max_images?: number | null;
  max_image_bytes?: number | null;
  max_total_bytes?: number | null;
  allowed_media_origins?: string[] | null;
  task_timeout_seconds?: number | null;
  result_ttl_seconds?: number | null;
  task_ttl_seconds?: number | null;
  [key: string]: unknown;
}

export interface Provider {
  id: string;
  base_url: string;
  max_concurrency?: number | null;
  keys: ProviderKey[];
  routes?: Record<string, string>;
  media_adapter?: MediaAdapterConfig | null;
  [key: string]: unknown;
}

export type ProviderUpdateKeyPatch = {
  name?: string;
  api_key?: string;
  enabled?: boolean;
  max_concurrency?: number | null;
};

export interface ProvidersResponse {
  providers: Provider[];
  config_revision?: string;
}

export interface KeyModelsResponse {
  models?: string[];
  [key: string]: unknown;
}

export interface ProbeResponse {
  probe_id?: string;
  status?: string;
  results?: unknown[];
  [key: string]: unknown;
}

export interface RouteTarget {
  provider: string;
  key: string;
  upstream_model: string;
  name?: string;
  enabled?: boolean;
  media_adapter?: MediaAdapterConfig | null;
  [key: string]: unknown;
}

export interface RouteEntry {
  id: string;
  aliases?: string[];
  routing_mode?: string;
  targets: RouteTarget[];
  endpoints?: Record<string, { primary?: { model?: string; key?: string | null } }> | null;
  [key: string]: unknown;
}

export interface RoutesResponse {
  routes: RouteEntry[];
  config_revision?: string;
}

export interface ModelKeyBinding {
  name: string;
  base_url?: string;
  enabled?: boolean;
  api_key_fingerprint?: string;
  max_concurrency?: number | null;
}

export interface ModelSummaryResponse {
  id: string;
  aliases?: string[];
  routing_mode?: string;
  reasoning_effort?: string | null;
  keys?: ModelKeyBinding[];
  endpoints?: Record<string, { primary?: { model?: string; key?: string | null } }> | null;
  [key: string]: unknown;
}

export interface ModelsResponse {
  models: ModelSummaryResponse[];
  config_revision?: string;
}

export interface UnifiedPlan {
  primary?: { model?: string; key?: string | null } | null;
}

export interface UnifiedModel {
  default?: UnifiedPlan | null;
  image?: UnifiedPlan | null;
  embeddings?: UnifiedPlan | null;
  speech?: UnifiedPlan | null;
  transcriptions?: UnifiedPlan | null;
  video?: UnifiedPlan | null;
  rerank?: UnifiedPlan | null;
  model?: string | null;
  key?: string | null;
  image_model?: string | null;
  image_key?: string | null;
  config_revision?: string;
  [key: string]: unknown;
}

export interface TaskParams {
  temperature?: number;
  top_p?: number;
  frequency_penalty?: number;
  presence_penalty?: number;
  top_k?: number;
  seed?: number;
  max_tokens?: number;
  stop?: string[];
  reasoning_effort?: string;
}

export interface Task {
  name: string;
  display_name?: string;
  workspace?: string;
  model?: string;
  fallback_model?: string | null;
  params?: TaskParams;
  [key: string]: unknown;
}

export interface TasksResponse {
  tasks?: Task[];
  config_revision?: string;
  [key: string]: unknown;
}

export interface TaskPayload {
  name?: string;
  model?: string | null;
  display_name?: string | null;
  fallback_model?: string | null;
  params?: TaskParams;
}

export interface WorkspaceSummary {
  name: string;
  /** GET /api/workspaces 返回的任务数；旧字段 tasks 仅为兼容历史数据。 */
  task_count?: number;
  tasks?: number;
  has_inference_key?: boolean;
  models?: string[] | null;
  [key: string]: unknown;
}

export interface WorkspacesResponse {
  workspaces: WorkspaceSummary[];
  config_revision?: string;
  [key: string]: unknown;
}

export interface AccessKeyEntry {
  id: string;
  name: string;
  enabled?: boolean;
  key_fingerprint?: string;
  providers?: string[];
  models?: string[];
  last_used_at?: string | null;
  [key: string]: unknown;
}

export interface AccessKeysResponse {
  access_keys: AccessKeyEntry[];
  config_revision: string;
}

export interface AccessKeyCreateOptions {
  key?: string;
  enabled?: boolean;
  providers?: string[] | null;
  models?: string[] | null;
}

export interface AccessKeyUpdateOptions {
  name?: string | null;
  enabled?: boolean;
  providers?: string[] | null;
  models?: string[] | null;
}

export interface AccessKeyCreateResponse extends AccessKeyEntry {
  key: string;
  config_revision?: string;
}

export interface WorkspaceCreateResponse extends WorkspaceSummary {
  api_key?: string;
  panel_key?: string;
  inference_key?: string;
  [key: string]: unknown;
}

export interface CPAInstance {
  id?: string;
  worker?: boolean;
  collect_usage?: boolean;
  base_url?: string;
  management_key?: string;
  [key: string]: unknown;
}

export interface CPAInstancesResponse {
  instances: CPAInstance[];
  config_revision?: string;
  can_create_worker?: boolean;
}

export interface CPACreateWorkerRequest {
  id: string;
  label: string;
  auto_start: boolean;
  bind_provider: boolean;
  config_revision: string;
}

export interface CPARuntimeConfigResponse {
  instance: string;
  /** CPA 配置的强 ETag；保存时必须原样回传，不能与 AMKR config_revision 混用。 */
  etag: string;
  debug?: boolean;
  request_retry?: number;
  strategy?: string;
  client_api_keys?: string[];
}

export interface CPARuntimeConfigPatch {
  etag: string;
  debug?: boolean;
  request_retry?: number;
  strategy?: string;
  client_api_keys?: string[];
}

export interface CPAAccountActionResponse {
  instance: string;
  auth_index: string;
  action: "status" | "fields" | "routing-reset";
}

export interface QuotaCapacity {
  status: "estimated" | "insufficient" | "ambiguous" | "incomplete" | "external";
  provisional?: boolean;
  retained?: boolean;
  estimated_at?: string;
  samples?: number;
  span_seconds?: number;
  required_drop?: number;
  reason?: "coverage" | "reset" | "samples" | "span" | "drop" | "requests" | "mixed";
  requests?: number;
  drop?: number;
  total_tokens?: number;
  remaining_tokens?: number;
  usage?: Array<{
    billing?: Billing;
    upstream_model_id: string;
    prompt_tokens: number;
    completion_tokens: number;
    cache_read_input_tokens: number;
    cache_creation_input_tokens: number;
  }>;
}

export interface QuotaForecast {
  analysis?: {
    typical_tokens?: number;
    cycles?: number;
    confidence?: "low" | "medium" | "high";
    backtests?: number;
    mae?: number;
    utilization?: number;
    utilization_cycles?: number;
  };
  capacity?: QuotaCapacity;
  status: "warming" | "stale" | "idle" | "exhausted" | "early" | "sustainable" | "unknown";
  rate_per_hour?: number;
  budget_per_hour?: number;
  exhaust_at?: string;
  trend?: { at: string; remaining: number }[];
}

export interface CPAQuotaWindow {
  key?: string;
  window_minutes?: number;
  resource?: "image" | "text";
  observed_at?: string;
  image_quota?: {
    requests: number;
    images?: number;
    unknown_requests?: number;
    partial?: boolean;
    total_images?: number;
    remaining_images?: number;
    per_image?: number;
    historical_per_image?: number;
    cycles?: number;
    confidence?: "low" | "medium" | "high";
    reason?: string;
  };
  label?: string;
  window?: string;
  group?: string;
  remaining?: number;
  forecast?: QuotaForecast;
  reset_at?: string | null;
  source?: string;
  status?: string;
  description?: string;
  [key: string]: unknown;
}

export interface CPASummaryMetric {
  key?: string;
  label?: string;
  value?: number | string;
  unit?: string;
  currency?: string;
  [key: string]: unknown;
}

export interface CPARecentBucket {
  time?: string;
  success?: number;
  failed?: number;
  [key: string]: unknown;
}

// 额度冻结：某个额度窗口硬性耗尽后，对应上游 Key 被临时摘出选路。
//
// 与配置里的 enabled 是两回事：冻结是自动的临时状态（到期或观测到有余额即解除），
// enabled 是人工长期开关。形状见 docs/design/quota-freeze.md 第 6 节。
export interface QuotaFreeze {
  provider_id: string;
  key_name: string;
  /** 厂商/订阅名，供界面显示（Claude、OpenCode Go…）。 */
  vendor?: string;
  /** subscription | cpa_instance | upstream。 */
  scope?: string;
  /** account_resource | upstream_header。 */
  source?: string;
  /** 触发冻结的账号标识（邮箱/文件名等）。 */
  account?: string;
  /** scope=cpa_instance 时非空。 */
  instance_id?: string;
  /** 窗口稳定标识，如 claude/5h。 */
  window_key?: string;
  /** 人话窗口标签，如「5 小时」。 */
  window_label?: string;
  /** 触发时的剩余比例（0..1）。 */
  remaining?: number;
  /** 触发时上游给的窗口状态词（rejected / exceeded…）。 */
  status?: string;
  /** 冻结触发方式：硬性耗尽或低于配置底限；旧后端缺省按 hard 处理。 */
  trigger?: "hard" | "threshold";
  /** trigger=threshold 时命中的底限（0..1）。 */
  threshold?: number;
  /** 本次冻结生效的模型白名单（真实 ID）；null 表示沿用全局默认。 */
  whitelist?: string[] | null;
  /** 额度窗口刷新时间；只用于说明，不作为自动解冻倒计时。 */
  reset_at?: string;
  frozen_at?: string;
  /** 内置计时器的自动解冻时刻（首次写入后只可提前、不会延后）；倒计时以此为准。 */
  expires_at?: string;
  /** 一句人话，界面直接显示。 */
  reason?: string;
  [key: string]: unknown;
}

export interface QuotaFreezesResponse {
  fetched_at?: string;
  /** false = 配置里 quota_freeze_interval_seconds=0，整套机制关闭。 */
  enabled?: boolean;
  interval_seconds?: number;
  last_evaluated_at?: string;
  /** 最近一次评估失败的原因（空串/缺省表示没有失败）。 */
  last_error?: string;
  freezes?: QuotaFreeze[];
  [key: string]: unknown;
}

export interface QuotaGuardStatus {
  enabled?: boolean;
  interval_seconds?: number;
  /** 5h 窗口的提前冻结底限（0..1）；0 表示不按底限提前冻结。 */
  threshold_5h?: number;
  /** 7d 窗口的提前冻结底限（0..1）；0 表示不按底限提前冻结。 */
  threshold_7d?: number;
  last_evaluated_at?: string;
  last_error?: string;
  [key: string]: unknown;
}

export interface QuotaFreezeReleaseResponse {
  released?: boolean;
  provider_id?: string;
  key_name?: string;
  /** 抑制窗口结束时间：在此之前即使读数仍耗尽也不会自动冻回去。 */
  suppressed_until?: string;
  [key: string]: unknown;
}

export interface CPAUsage {
  image_requests?: number;
  images?: number;
  unknown_image_requests?: number;
  incomplete?: boolean;
  missing_requests?: number;
  requests: number;
  failed: number;
  usage: Array<NonNullable<QuotaCapacity["usage"]>[number] & {
    service_tier?: string;
    effective_service_tier?: string;
    response_service_tier?: string;
    requests?: number;
    incomplete?: boolean;
    failed?: boolean;
  }>;
}

export type CPAServiceTierPolicy = "follow" | "standard" | "fast" | "ultrafast";

export type CPAAccountFields = { label?: string; note?: string; service_tier_policy?: CPAServiceTierPolicy };

export interface CPAAccount {
  /** 只有支持按凭据控制推理速度的托管 Worker 才会返回。 */
  service_tier_policy?: CPAServiceTierPolicy;
  /** 分资源去重后的展示窗口，不替代 windows 的原始冻结读数。 */
  display_windows?: CPAQuotaWindow[];
  usage_today?: CPAUsage;
  usage_month?: CPAUsage;
  /** 该账号是否有硬性耗尽的额度窗口。 */
  quota_exhausted?: boolean;
  /** 该账号是否有低于 5h/7d 配置底限的额度窗口。 */
  quota_below_floor?: boolean;
  auth_index?: string | number;
  name?: string;
  label?: string;
  note?: string;
  email?: string;
  provider?: string;
  account_type?: string;
  project_id?: string;
  status?: string;
  status_message?: string;
  disabled?: boolean;
  unavailable?: boolean;
  success?: number;
  failed?: number;
  supports_quota?: boolean;
  quota_error?: string;
  cooldowns?: { scope?: string; reason?: string; model_key?: string; retry_at?: string }[] | null;
  plan?: string;
  tier_id?: string;
  windows?: CPAQuotaWindow[];
  summary?: CPASummaryMetric[];
  model_quotas?: Record<string, { windows?: CPAQuotaWindow[]; [key: string]: unknown }>;
  recent_requests?: CPARecentBucket[];
  server_time_offset_ms?: number;
  signals?: Record<string, unknown>;
  [key: string]: unknown;
}

export type CPAWorkerAction = "start" | "stop" | "restart";

export interface CPAWorkerStatus {
  state: "stopped" | "starting" | "running" | "stopping" | "restarting" | "failed" | "disabled";
  pid?: number;
  error?: string;
}

export interface CPAAccountInstance {
  worker?: CPAWorkerStatus;
  usage_status?: "warming" | "active" | "error" | "disabled" | "unsupported" | "off";
  id: string;
  label?: string;
  base_url?: string;
  ok?: boolean;
  observed_at?: string;
  error?: string;
  accounts?: CPAAccount[];
  /** base_url 指向该实例的供应商 ID 列表。 */
  linked_providers?: string[];
  /** 实例内启用账号是否全部硬性耗尽。 */
  all_accounts_exhausted?: boolean;
  /** 实例内启用账号是否全部低于配置的 5h/7d 底限；可与 all_accounts_exhausted 同为 true。 */
  all_accounts_below_floor?: boolean;
  /** 该实例关联供应商下当前被冻结的 Key。 */
  frozen_keys?: Array<{ provider_id: string; key_name: string }>;
  [key: string]: unknown;
}

export interface CPASubscription {
  id?: string;
  kind?: string;
  vendor?: string;
  provider_id?: string;
  key_name?: string;
  base_url?: string;
  ok?: boolean;
  observed_at?: string;
  plan?: string;
  tier_id?: string;
  account?: string;
  status?: string;
  windows?: CPAQuotaWindow[];
  summary?: CPASummaryMetric[];
  signals?: Record<string, unknown>;
  error?: string;
  /** 该订阅出处的那把 Key 当前是否被冻结。 */
  freeze?: QuotaFreeze;
  [key: string]: unknown;
}

export interface ProviderAccountResource {
  provider_id: string;
  key_name: string;
  enabled: boolean;
  models: string[];
  freeze?: QuotaFreeze;
}

export interface CPAAccountsResponse {
  config_revision?: string;
  provider_keys?: ProviderAccountResource[];
  fetched_at?: string;
  /** 全部当前冻结（与 GET /api/quota-freezes 的 freezes 同形）。 */
  freezes?: QuotaFreeze[];
  /** 后台巡检状态。 */
  guard?: QuotaGuardStatus;
  instances?: CPAAccountInstance[];
  subscriptions?: CPASubscription[];
  accounts?: CPAAccount[];
  [key: string]: unknown;
}

export interface CPAResetCredit {
  id?: string;
  program?: string;
  status?: string;
  remaining_count?: number;
  granted_at?: string;
  expires_at?: string | null;
  usable?: boolean;
  [key: string]: unknown;
}

export interface CPAResetCreditsInfo {
  provider?: string;
  available_count?: number;
  redeemable_count?: number;
  eligible?: boolean;
  credits?: CPAResetCredit[];
  next_credit_id?: string | null;
  cooldown_until?: string | null;
  error?: string;
  reason?: string;
  [key: string]: unknown;
}

export interface CPAResetCreditsAccount extends CPAAccount {
  reset_credits?: CPAResetCreditsInfo;
}

export interface CPAResetCreditsInstance {
  id: string;
  label?: string;
  base_url?: string;
  ok?: boolean;
  error?: string;
  accounts?: CPAResetCreditsAccount[];
  [key: string]: unknown;
}

export interface CPAResetCreditsResponse {
  fetched_at?: string;
  instances?: CPAResetCreditsInstance[];
  [key: string]: unknown;
}

export interface CPAQuotaRecheck {
  quota: "available" | "limited" | "unknown" | "disabled";
  routing: "cleared" | "manual" | "none" | "failed" | "unknown";
  released: number;
  retrying?: boolean;
}

export interface CPAResetCreditUseResponse {
  outcome?: string;
  recheck?: CPAQuotaRecheck;
  instance?: string;
  auth_index?: string;
  provider?: string;
  credit_id?: string;
  request_id?: string;
  message?: string;
  [key: string]: unknown;
}

export interface V1Model {
  id: string;
  [key: string]: unknown;
}

export interface V1ModelsResponse {
  data?: V1Model[];
  [key: string]: unknown;
}

export interface QuotaFreezePolicy {
  scope: "cpa_instance" | "subscription";
  /** CPA 实例 ID，或 provider_id/key_name。 */
  target: string;
  /** 缺省视为 true；false 表示该账号不参与自动冻结。 */
  enabled?: boolean;
  /** null/缺省表示继承全局；数值范围为 0..1。 */
  threshold_5h?: number | null;
  threshold_7d?: number | null;
  /** null/缺省表示继承全局；[] 表示明确无白名单。 */
  whitelist?: string[] | null;
}

export interface RouteTraceSettings {
  enabled: boolean;
  retention_hours: number;
}

/** 凭据脱敏命中后的处置动作。 */
export type RedactionAction = "mask" | "warn" | "block" | "route";

/** 自定义规则：命中内容统一归入 custom 类别。 */
export interface CredentialRedactionRule {
  name: string;
  /** Go RE2 全匹配片段，由服务端解释。 */
  pattern: string;
}

/** 工作空间覆盖：只覆盖动作，其余继承全局。 */
export interface CredentialRedactionWorkspaceOverride {
  action: RedactionAction;
}

/** GET/PUT /api/settings 的 credential_redaction：读写都是完整对象，不做局部合并。 */
export interface CredentialRedactionSettings {
  enabled: boolean;
  action: RedactionAction;
  // 旧数据可能仍带 restore / restore_mode：不再读取，也不会随保存提交。
  /** 只控制内置类别，非空。 */
  categories: string[];
  rules: CredentialRedactionRule[];
  /** 仅当命中值与例外项完全相同时豁免；受管凭据不可豁免。 */
  exceptions: string[];
  trusted_providers: string[];
  trusted_model: string;
  workspaces: Record<string, CredentialRedactionWorkspaceOverride>;
}

export interface CredentialRedactionPreviewRequest {
  text: string;
  credential_redaction: CredentialRedactionSettings;
  workspace?: string;
}

/** 预览返回：text 一律是替换后的文本，不还原，也不回传明文命中项。 */
export interface CredentialRedactionPreview {
  text: string;
  counts: Record<string, number>;
  action: string;
}

export interface SettingsData {
  route_trace?: RouteTraceSettings;
  credential_redaction?: CredentialRedactionSettings;
  host?: string;
  port?: number;
  max_retries?: number;
  request_timeout?: number;
  stream_first_byte_timeout?: number;
  stream_idle_timeout?: number;
  quota_freeze_threshold_5h?: number;
  quota_freeze_threshold_7d?: number;
  quota_freeze_threshold_whitelist?: string[];
  quota_freeze_policies?: QuotaFreezePolicy[];
  local_auth_enabled?: boolean;
  local_api_key_fingerprint?: string;
  [key: string]: unknown;
}

export interface SettingsResponse {
  config_revision?: string;
  settings?: SettingsData;
  local_api_key?: string;
  local_api_key_fingerprint?: string;
  [key: string]: unknown;
}

export interface ToolResponse {
  version?: string;
  latest_version?: string;
  update_available?: boolean;
  release_url?: string | null;
  source?: string;
  error?: string | null;
  webui_available?: boolean;
  webui_enabled?: boolean;
  webui_mounted?: boolean;
  webui_path?: string;
  [key: string]: unknown;
}

export interface ServiceActionResponse {
  [key: string]: unknown;
}

export interface IntegrationEntry {
  agent?: string;
  display_name?: string;
  target_path?: string;
  target_exists?: boolean;
  backup_available?: boolean;
  current_is_applied?: boolean;
  error?: string | null;
  [key: string]: unknown;
}

export interface IntegrationsResponse {
  agents?: Array<Record<string, unknown>>;
  integrations?: IntegrationEntry[];
  [key: string]: unknown;
}

export interface UpdateStatusResponse {
  supported?: boolean;
  available?: boolean;
  current_version?: string;
  latest_version?: string;
  version?: string;
  message?: string;
  release_url?: string | null;
  update_available?: boolean;
  [key: string]: unknown;
}

export type UpdateChannel = "worker" | "host";
export type UpdateAction = "check" | "install" | "clear" | "rollback";

export interface UpdatePolicy {
  mode: "off" | "check" | "patch";
  interval_minutes: number;
  window_start: string;
  window_end: string;
  timezone: string;
  defer_until: string;
  exclusive_worker?: boolean;
  locked?: boolean;
}

export interface UpdateArtifact {
  source: string;
  tag: string;
  asset: string;
  asset_version: string;
  sdk_version?: string;
  protocol?: number;
  os: string;
  arch: string;
  digest: string;
}

export interface UpdateAutomation {
  policy: UpdatePolicy;
  revision: number;
  current: string;
  host_version: string;
  phase: string;
  installed?: UpdateArtifact;
  candidate?: UpdateArtifact;
  latest?: string;
  last_check?: string;
  last_success?: string;
  last_failure?: string;
  next_check?: string;
  reason?: string;
  quarantined?: string;
  rollback?: string;
  installable: boolean;
  can_rollback?: boolean;
  disabled_reason?: string;
  history?: { at: string; phase: string; message: string }[];
}

export interface ConfigExportResponse {
  config?: Record<string, unknown>;
  config_revision?: string;
  imported?: boolean;
  added_models?: number;
  added_keys?: number;
  skipped_keys?: number;
  [key: string]: unknown;
}

// —— 推理面 ——

export interface ChatMessage {
  role: string;
  content?: string | null;
  reasoning_content?: string | null;
  [key: string]: unknown;
}

export interface ChatCompletionRequest {
  model?: string;
  messages?: ChatMessage[];
  stream?: boolean;
  [key: string]: unknown;
}

export interface ChatUsage {
  prompt_tokens?: number;
  completion_tokens?: number;
  total_tokens?: number;
  [key: string]: unknown;
}

export interface ChatChunkDelta {
  content?: string;
  reasoning_content?: string;
  reasoning?: string;
}

export interface ChatStreamChunk {
  content: string;
  reasoning: string;
  deltaContent: string;
  deltaReasoning: string;
  usage: ChatUsage | null;
  raw: unknown;
}

export interface ChatResult {
  message: {
    role: string;
    content: string;
    reasoning_content: string;
  };
  usage: ChatUsage | null;
  duration: number;
  ttft: number;
  raw: unknown;
  aborted?: boolean;
}

export interface ImageGenerationRequest {
  prompt?: string;
  [key: string]: unknown;
}

export interface ImageGenerationResult {
  data: Array<Record<string, unknown>>;
  created?: number;
  duration: number;
  raw: unknown;
}
