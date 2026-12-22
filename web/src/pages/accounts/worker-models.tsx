import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { request } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import { errorText } from "@/lib/format";
import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { Checkbox } from "@/components/ui/Checkbox";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Banner } from "@/components/ui/Banner";

interface Catalog { models: string[]; provider: string; key: string; config_revision: string }

export function WorkerModels({id}: {id:string}) {
  const path = `/api/cpa-instances/${encodeURIComponent(id)}/worker/models`;
  const cache = useQueryClient();
  const [catalog,setCatalog] = useState<Catalog>();
  const [selected,setSelected] = useState<string[]>([]);
  const [prefix,setPrefix] = useState("");
  const [bind,setBind] = useState(false);
  const [busy,setBusy] = useState(false);
  const [error,setError] = useState("");
  async function discover() {
    setBusy(true);
    try {
      setCatalog(await request<Catalog>(path));
      setSelected([]); setPrefix(""); setBind(false); setError("");
    } catch (e) { toast.error(errorText(e)); } finally { setBusy(false); }
  }
  async function save() {
    if (busy || !catalog || !selected.length) return;
    setBusy(true);
    try {
      const result = await request<{imported:number}>(`${path}/import`, {method:"POST", body:{
        config_revision:catalog.config_revision, models:selected, prefix:prefix.trim(), bind_provider:bind,
      }});
      setCatalog(undefined);
      toast.success(`已导入 ${result.imported} 个模型，请确认供应商 Key 已启用。`);
      for (const queryKey of [queryKeys.models(),queryKeys.providers(),queryKeys.settings(),queryKeys.cpaAccounts()]) void cache.invalidateQueries({queryKey});
    } catch(e) { setError(errorText(e)); } finally { setBusy(false); }
  }
  return <>
    <Button size="sm" loading={busy && !catalog} onClick={() => void discover()}>发现模型</Button>
    {catalog && <Dialog open title={`导入模型 · ${id}`} description="仅新增选中的模型，不覆盖同名模型或别名，不修改既有选路。" preventClose={busy}
      onOpenChange={(open) => { if (!open && !busy) setCatalog(undefined); }}
      footer={<><Button disabled={busy} onClick={() => setCatalog(undefined)}>取消</Button>
        <Button variant="primary" loading={busy} disabled={!selected.length || (!catalog.provider && !bind)} onClick={() => void save()}>导入已选（{selected.length}）</Button></>}>
      <div className="space-y-3">
        {error && <Banner tone="critical">{error}</Banner>}
        {catalog.provider ? <p>绑定：{catalog.provider} / {catalog.key}（保留原启用状态）</p> :
          <Checkbox checked={bind} onCheckedChange={setBind} label={`同时创建供应商 ${id}`} description="推理 Key 默认停用，按供应商权限可见。请在确认实例就绪后手动启用。" />}
        <Field label="本地模型前缀" hint="用于避开名称冲突，最多一次导入 100 个。"><Input value={prefix} maxLength={64} onChange={e => setPrefix(e.target.value)} /></Field>
        <div className="max-h-64 space-y-2 overflow-auto">
          {!catalog.models.length && <p>没有可用模型，请先添加账号并重启实例。</p>}
          {catalog.models.map(model => <Checkbox key={model} label={prefix.trim()+model} checked={selected.includes(model)}
            disabled={busy || (selected.length >= 100 && !selected.includes(model))}
            onCheckedChange={on => setSelected(old => on ? [...old,model] : old.filter(v=>v!==model))} />)}
        </div>
      </div>
    </Dialog>}
  </>;
}
