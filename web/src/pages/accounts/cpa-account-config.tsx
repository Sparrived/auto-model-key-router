import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api } from "@/lib/api";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAAccount, CPAAccountFields, CPAAccountInstance, CPAServiceTierPolicy } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Sheet } from "@/components/ui/Sheet";
import { Textarea } from "@/components/ui/Textarea";

const speedOptions = [
  { value: "follow", label: "跟随客户端" },
  { value: "standard", label: "强制标准" },
  { value: "fast", label: "强制 Fast" },
  { value: "ultrafast", label: "强制 Ultrafast" },
];

export function SpeedBadge({ policy }: { policy?: CPAServiceTierPolicy }) {
  if (!policy || policy === "follow") return null;
  return <Badge tone={policy === "standard" ? "neutral" : "accent"}>{speedOptions.find((o) => o.value === policy)?.label}</Badge>;
}

interface Props {
  instance: CPAAccountInstance;
  account: CPAAccount;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
}

// 独立抽屉与详情页共用字段和提交逻辑。轮询更新账号时，未编辑的字段仍取最新值。
export function CPAAccountConfigSheet({ instance, account, open = true, onOpenChange }: Props) {
  const client = useQueryClient();
  const [changes, setChanges] = useState<CPAAccountFields>({});
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState("");
  const authIndex = String(account.auth_index ?? "");
  const identifiable = Boolean(authIndex && account.name);
  const initial = { label: account.label ?? "", note: String(account.note ?? ""), service_tier_policy: account.service_tier_policy };
  const draft = { ...initial, ...changes };
  const fields: CPAAccountFields = {};
  if (draft.label !== initial.label) fields.label = draft.label.trim();
  if (draft.note !== initial.note) fields.note = draft.note.trim();
  if (draft.service_tier_policy !== initial.service_tier_policy) {
    fields.service_tier_policy = draft.service_tier_policy;
  }
  // 轮询可能只读到凭据、暂时没读到档位。不能悄悄丢掉速度草稿而只保存其他字段。
  const policyUnavailable = Boolean(changes.service_tier_policy && !initial.service_tier_policy);
  const canSave = identifiable && !policyUnavailable;
  const dirty = Object.keys(fields).length > 0;

  async function save() {
    if (saving || !canSave) return;
    if (!dirty) {
      onOpenChange?.(false);
      return;
    }
    setSaving(true);
    setSaveError("");
    try {
      await api.updateCPAAccountFields(instance.id, authIndex, account.name || "", fields);
      toast.success("CPA 账号信息已保存。");
      await client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
      setChanges({});
      onOpenChange?.(false);
    } catch (error) {
      setSaveError(errorText(error));
    } finally {
      setSaving(false);
    }
  }

  const disabled = saving || !identifiable;
  const form = (
    <div className="space-y-4">
      {!identifiable ? <Banner tone="critical">账号缺少 name 或 auth_index，无法安全定位到 CPA 凭据。</Banner> : null}
      <div className={onOpenChange ? "space-y-4" : "grid gap-3 sm:grid-cols-2"}>
        <Field label="显示名称" hint="留空可清除自定义名称。">
          <Input value={draft.label} disabled={disabled} onChange={(e) => setChanges({ ...changes, label: e.target.value })} />
        </Field>
        <Field label="备注" hint="用于记录用途、归属或运维说明。">
          <Textarea className={onOpenChange ? "min-h-28" : "min-h-16"} value={draft.note} disabled={disabled} onChange={(e) => setChanges({ ...changes, note: e.target.value })} />
        </Field>
      </div>
      {draft.service_tier_policy ? (
        <Field label="推理速度" hint="仅对这个账号生效。强制标准会移除加速请求；Fast 和 Ultrafast 可能消耗更多额度，实际档位取决于订阅权益和模型。">
          <Select
            value={draft.service_tier_policy}
            options={speedOptions}
            disabled={disabled || policyUnavailable}
            onChange={(e) => setChanges({ ...changes, service_tier_policy: e.target.value as CPAServiceTierPolicy })}
          />
        </Field>
      ) : null}
      {policyUnavailable ? <Banner tone="warn">暂时无法读取推理速度，已保留草稿。请等账号刷新后再一起保存。</Banner> : null}
      {saveError ? <Banner tone="critical" title="保存 CPA 账号信息失败">{saveError}</Banner> : null}
    </div>
  );
  if (!onOpenChange) {
    return (
      <div className="space-y-3 rounded-panel border border-rule bg-panel p-3.5">
        <div className="flex items-center justify-between gap-2">
          <span className="text-dense font-semibold text-ink">账号配置</span>
          {dirty ? <Button size="sm" variant="primary" loading={saving} disabled={!canSave} onClick={() => void save()}>保存到 CPA</Button> : null}
        </div>
        {form}
      </div>
    );
  }
  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      title={(account.label || account.name || authIndex) + " · 账号配置"}
      subtitle={(instance.label || instance.id) + " · 只提交改动的账号设置，不回传 token 或自定义请求头。"}
      width="md"
      dirty={dirty}
      onSave={canSave ? save : undefined}
      saveLabel="保存到 CPA"
      saving={saving}
    >
      {form}
    </Sheet>
  );
}
