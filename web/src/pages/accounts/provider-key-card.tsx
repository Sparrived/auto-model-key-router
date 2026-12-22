import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { navigate } from "@/app/router";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { api } from "@/lib/api";
import { errorText } from "@/lib/format";
import { freezeLookupKey, freezeReasonText } from "@/lib/quota-freeze";
import { queryKeys } from "@/lib/query-keys";
import type { ProviderAccountResource, QuotaFreeze } from "@/lib/types";

interface Props {
  entry: ProviderAccountResource;
  revision?: string;
  releasing: string | null;
  release: (freeze: QuotaFreeze) => void;
}

export function ProviderKeyCard({ entry, revision, releasing, release }: Props) {
  const { provider_id: provider, key_name: name, models, enabled, freeze } = entry;
  const confirm = useConfirm();
  const client = useQueryClient();
  const [busy, setBusy] = useState(false);
  async function toggle() {
    if (!revision || busy) return;
    const action = enabled ? "停用" : "启用";
    if (!await confirm({ title: `${action}供应商 Key？`, confirmLabel: `确认${action}`, danger: enabled,
      message: `将${action} ${provider} · ${name}，影响绑定这把 Key 的 ${models.length} 个模型。此操作不会解除额度冻结。` })) return;
    setBusy(true);
    try {
      await api.updateProviderKey(revision, provider, name, { enabled: !enabled });
      toast.success(`已${action} ${provider} · ${name}`);
    } catch (error) {
      toast.error(errorText(error));
    } finally {
      await Promise.all([queryKeys.cpaAccounts(), queryKeys.providers(), queryKeys.routes(), queryKeys.settings()]
        .map(queryKey => client.invalidateQueries({ queryKey })));
      setBusy(false);
    }
  }
  return <article className="account-card flex min-w-0 flex-col gap-3 rounded-panel border border-rule bg-panel p-3">
    <div>
      <p className="mb-1 truncate text-meta text-ink-3">{provider}</p>
      <h3 className="truncate text-body font-semibold text-ink" title={name}>{name}</h3>
      <div className="mt-1 flex flex-wrap gap-1.5">
        <Badge tone="neutral">供应商 Key</Badge>
        <Badge tone={enabled ? "good" : "neutral"}>{enabled ? "已启用" : "已停用"}</Badge>
        {freeze && <Badge tone="warn">额度冻结</Badge>}
      </div>
    </div>
    {freeze && <p className="text-meta text-ink-2">{freezeReasonText(freeze)}</p>}
    {models.length ? <details className="text-meta text-ink-2">
      <summary className="cursor-pointer">关联模型 · {models.length}</summary>
      <p className="mt-1 break-all">{models.join("、")}</p>
    </details> : <p className="text-meta text-ink-3">尚未绑定模型</p>}
    <div className="flex flex-wrap gap-2">
      <Button size="sm" onClick={() => navigate("providers", { id: provider })}>管理 Key</Button>
      <Button size="sm" variant="secondary" disabled={!revision} loading={busy} onClick={() => void toggle()}>{enabled ? "停用" : "启用"}</Button>
      {freeze && <Button size="sm" loading={releasing === freezeLookupKey(provider, name)} onClick={() => release(freeze)}>解除冻结</Button>}
    </div>
  </article>;
}
