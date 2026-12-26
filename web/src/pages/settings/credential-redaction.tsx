import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Switch } from "@/components/ui/Switch";
import { Textarea } from "@/components/ui/Textarea";
import { api } from "@/lib/api";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import {
  REDACTION_ACTIONS, REDACTION_CATEGORIES, describeHits, needsTrustedRoute,
  redactionActionLabel, redactionWarnings, validateRedaction,
} from "@/lib/credential-redaction";
import type { CredentialRedactionPreview, CredentialRedactionSettings, RedactionAction } from "@/lib/types";

type Props = {
  value: CredentialRedactionSettings;
  onChange: (value: CredentialRedactionSettings) => void;
  disabled: boolean;
  error?: string;
};

const options = (items: string[]) => [...new Set(items.filter(Boolean))].map((value) => ({ value, label: value }));
const toggle = (items: string[], item: string) => items.includes(item) ? items.filter((v) => v !== item) : [...items, item];

export function CredentialRedaction({ value, onChange, disabled, error }: Props) {
  const [expanded, setExpanded] = useState(false);
  const [preview, setPreview] = useState(false);
  const open = expanded || !!error;
  const route = needsTrustedRoute(value);
  const providers = useQuery({ queryKey: queryKeys.providers(), queryFn: api.providers, enabled: open && route });
  const models = useQuery({ queryKey: queryKeys.models(), queryFn: api.models, enabled: open && route });
  const spaces = useQuery({ queryKey: queryKeys.workspaces(), queryFn: api.workspaces, enabled: open || preview });
  const workspaces = options(["default", ...(spaces.data?.workspaces.map((s) => s.name) ?? []), ...Object.keys(value.workspaces)]);
  const update = (patch: Partial<CredentialRedactionSettings>) => onChange({ ...value, ...patch });
  const setSpace = (name: string, action: string) => {
    const overrides = { ...value.workspaces };
    if (!action) delete overrides[name];
    else return update({ workspaces: { ...overrides, [name]: { action: action as RedactionAction } } });
    update({ workspaces: overrides });
  };
  const warnings = redactionWarnings(value);
  const selected = REDACTION_ACTIONS.find((item) => item.value === value.action);
  return (
    <section className="space-y-3 border-t border-rule pt-4" aria-label="凭据脱敏">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <Switch
          label="凭据脱敏" checked={value.enabled} disabled={disabled}
          description="发送前检查对话和工具历史中的凭据，不扫描图片和上传文件。"
          onCheckedChange={(enabled) => { update({ enabled }); if (enabled) setExpanded(true); }}
        />
        <div className="flex gap-2">
          <Button size="sm" onClick={() => setPreview(true)}>脱敏预览</Button>
          <Button size="sm" aria-expanded={open} onClick={() => setExpanded(!open)}>{open ? "收起策略" : "配置策略"}</Button>
        </div>
      </div>
      {value.enabled && !open && <p className="text-meta text-ink-3">{selected?.label} · {value.categories.length} 类检测 · {value.rules.length} 条自定义规则 · {Object.keys(value.workspaces).length} 个空间覆盖</p>}
      {warnings.length > 0 && <Banner tone="warn">{warnings.map((warning) => <p key={warning}>{warning}</p>)}</Banner>}
      {open && (
        <fieldset disabled={disabled} className="min-w-0 space-y-4">
          <div className="grid items-start gap-4 sm:grid-cols-2">
            <Field label="命中时" hint={selected?.hint}>
              <Select value={value.action} options={REDACTION_ACTIONS} onChange={(e) => update({ action: e.target.value as RedactionAction })} />
            </Field>
            <Switch label="还原回复正文" checked={value.restore} disabled={disabled}
              description="仅在遮蔽模式下还原本次请求的可见文本。工具参数、思考、签名和错误不还原。"
              onCheckedChange={(restore) => update({ restore })} />
          </div>
          <fieldset className="flex flex-wrap gap-x-5 gap-y-2">
            <legend className="mb-2 text-body font-medium">检测类别</legend>
            {REDACTION_CATEGORIES.map((item) => (
              <label key={item.value} className="flex items-center gap-2 text-body">
                <input type="checkbox" checked={value.categories.includes(item.value)}
                  onChange={() => update({ categories: toggle(value.categories, item.value) })} />{item.label}
              </label>
            ))}
          </fieldset>
          <details className="space-y-3">
            <summary className="cursor-pointer text-body font-medium">自定义规则与例外 · {value.rules.length} / {value.exceptions.length}</summary>
            <p className="text-meta text-ink-3">使用 Go RE2，替换匹配的完整片段。例外仅豁免完全相同的值，不能豁免受管凭据。规则和例外会写入配置，请勿在此填入真实密钥。</p>
            {value.rules.map((rule, i) => (
              <div className="grid gap-2 sm:grid-cols-[1fr_2fr_auto]" key={i}>
                {(["name", "pattern"] as const).map((key) => (
                  <Input key={key} autoComplete="off" spellCheck={false} aria-label={`规则 ${i + 1} ${key === "name" ? "名称" : "正则"}`}
                    value={rule[key]} placeholder={key === "name" ? "规则名称" : "例：DEMO-[A-Z0-9]{12}"}
                    onChange={(e) => update({ rules: value.rules.map((r, n) => n === i ? { ...r, [key]: e.target.value } : r) })} />
                ))}
                <Button size="sm" variant="danger-ghost" onClick={() => update({ rules: value.rules.filter((_, n) => n !== i) })}>移除规则</Button>
              </div>
            ))}
            {value.exceptions.map((entry, i) => (
              <div className="flex gap-2" key={i}>
                <Input value={entry} aria-label={`精确例外 ${i + 1}`} placeholder="不替换的示例值" autoComplete="off" spellCheck={false}
                  onChange={(e) => update({ exceptions: value.exceptions.map((v, n) => n === i ? e.target.value : v) })} />
                <Button size="sm" variant="danger-ghost" onClick={() => update({ exceptions: value.exceptions.filter((_, n) => n !== i) })}>移除例外</Button>
              </div>
            ))}
            <div className="flex flex-wrap gap-2">
              <Button size="sm" disabled={value.rules.length >= 32} onClick={() => update({ rules: [...value.rules, { name: "", pattern: "" }] })}>添加规则</Button>
              <Button size="sm" disabled={value.exceptions.length >= 256} onClick={() => update({ exceptions: [...value.exceptions, ""] })}>添加例外</Button>
            </div>
          </details>
          <details className="space-y-3">
            <summary className="cursor-pointer text-body font-medium">工作空间覆盖 · {Object.keys(value.workspaces).length}</summary>
            <p className="text-meta text-ink-3">仅覆盖动作。访问密钥始终执行全局策略，不能通过指定空间降低保护。</p>
            {spaces.error && <Banner tone="warn">无法读取工作空间：{errorText(spaces.error)}</Banner>}
            <div className="grid gap-3 sm:grid-cols-2">
              {workspaces.map(({ value: name }) => (
                <Field label={name} key={name}>
                  <Select value={value.workspaces[name]?.action ?? ""} options={[{ value: "", label: `继承全局 · ${selected?.label}` }, ...REDACTION_ACTIONS]}
                    onChange={(e) => setSpace(name, e.target.value)} />
                </Field>
              ))}
            </div>
          </details>
          {route && (
            <div className="grid gap-3 rounded-control border border-rule p-3">
              <Field label="可信目标模型" hint="仅限具体模型。所有启用的 Key 必须归属下方勾选的供应商，否则在本地拒绝请求。">
                <Select value={value.trusted_model} placeholder="选择模型" options={options([...(models.data?.models.map((m) => m.id) ?? []), value.trusted_model])}
                  onChange={(e) => update({ trusted_model: e.target.value })} />
              </Field>
              <fieldset className="flex flex-wrap gap-3">
                <legend className="mb-2 text-body font-medium">允许接收原文的供应商</legend>
                {options([...(providers.data?.providers.map((p) => p.id) ?? []), ...value.trusted_providers]).map(({ value: id }) => (
                  <label key={id} className="flex items-center gap-2 break-all text-body">
                    <input type="checkbox" checked={value.trusted_providers.includes(id)}
                      onChange={() => update({ trusted_providers: toggle(value.trusted_providers, id) })} />{id}
                  </label>
                ))}
              </fieldset>
              {(models.error || providers.error) && <Banner tone="critical">无法加载模型或供应商，请刷新后重试。</Banner>}
            </div>
          )}
          {error && <Banner tone="critical">{error}</Banner>}
        </fieldset>
      )}
      {preview && <Preview draft={value} spaces={workspaces} close={() => setPreview(false)} />}
    </section>
  );
}

// 关闭即卸载，样本和结果不进入查询缓存、设置草稿或浏览器持久存储。
function Preview({ draft, spaces, close }: { draft: CredentialRedactionSettings; spaces: { value: string; label: string }[]; close: () => void }) {
  const [workspace, setWorkspace] = useState("default");
  const [text, setText] = useState("");
  const [result, setResult] = useState<CredentialRedactionPreview>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function preview() {
    setResult(undefined);
    const invalid = validateRedaction(draft)[0];
    if (invalid) { setError(invalid); return; }
    setBusy(true);
    setError("");
    try {
      setResult(await api.previewCredentialRedaction({ workspace, text, credential_redaction: draft }));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }
  return (
    <Dialog open title="脱敏预览" onOpenChange={(open) => { if (!open) close(); }}
      description="使用当前草稿模拟遮蔽。样本会发送到本 AMKR 服务，不调用上游、不保存。建议使用测试值。"
      footer={<>
        <Button onClick={close}>关闭并清空</Button>
        <Button variant="primary" disabled={!text} loading={busy} onClick={preview}>检查文本</Button>
      </>}
    >
      <div className="space-y-3">
        <Field label="模拟工作空间">
          <Select options={spaces} value={workspace} disabled={busy} onChange={(e) => { setWorkspace(e.target.value); setResult(undefined); }} />
        </Field>
        <Field label="测试文本" hint="最多 64 KiB；未命中的内容会原样显示。">
          <Textarea rows={5} value={text} disabled={busy} spellCheck={false} autoComplete="off" placeholder="例如：DATABASE_PASSWORD=demo-password-123"
            onChange={(e) => { setText(e.target.value); setResult(undefined); }} />
        </Field>
        {error && <Banner tone="critical">{error}</Banner>}
        {result && (
          <div className="space-y-2" aria-live="polite">
            <p className="text-body">{describeHits(result.counts) || "未命中"}</p>
            <p className="text-meta text-ink-3">{draft.enabled ? `命中时执行：${redactionActionLabel(result.action)}` : "当前未开启，实际请求不会脱敏"}。下方只展示替换效果。</p>
            <Textarea rows={5} aria-label="遮蔽结果" value={result.text} readOnly spellCheck={false} />
          </div>
        )}
      </div>
    </Dialog>
  );
}
