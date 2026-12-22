import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { Dialog } from "@/components/ui/Dialog";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { api } from "@/lib/api";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";

// 不复用「管理实例」的整表草稿，也不把含外部管理密钥的实例清单放进查询缓存。
export function CreateWorker() {
  const [open, setOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [revision, setRevision] = useState("");

  async function prepare() {
    setLoading(true);
    setOpen(true);
    try {
      const data = await api.cpaInstances();
      setRevision(data.can_create_worker === true ? data.config_revision ?? "" : "");
    } catch (error) {
      setOpen(false);
      toast.error(errorText(error));
    } finally {
      setLoading(false);
    }
  }

  return <>
    <Button size="sm" variant="primary" loading={loading} onClick={() => void prepare()}>新建托管实例</Button>
    {open && (loading ? (
      <Dialog open title="正在检查托管权限" description="正在读取本机配置版本…" onOpenChange={setOpen} />
    ) : <CreateWorkerDialog revision={revision} close={() => setOpen(false)} />)}
  </>;
}

function CreateWorkerDialog({ revision, close }: { revision: string; close: () => void }) {
  const client = useQueryClient();
  const [id, setId] = useState("");
  const [label, setLabel] = useState("");
  const [autoStart, setAutoStart] = useState(false);
  const [bindProvider, setBindProvider] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const valid = /^[a-z0-9-]{1,64}$/.test(id.trim());

  async function create() {
    if (saving || !revision || !valid) return;
    setSaving(true);
    setError("");
    try {
      const result = await api.createCPAWorker({
        id: id.trim(), label: label.trim(), auto_start: autoStart, bind_provider: bindProvider, config_revision: revision,
      });
      close();
      toast.success(`已创建 ${result.id}（${result.base_url}），请在实例卡片上启动。${bindProvider ? "启动后请到供应商页启用 worker 密钥。" : ""}`);
      void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
      void client.invalidateQueries({ queryKey: queryKeys.settings() });
      if (bindProvider) void client.invalidateQueries({ queryKey: queryKeys.providers() });
    } catch (cause) {
      setError(errorText(cause));
      setSaving(false);
    }
  }

  return <Dialog open onOpenChange={(next) => { if (!next && !saving) close(); }} preventClose={saving} hideClose={saving}
    title="新建托管实例" description="仅限本机直连且已开启运维。启动前需另行安装 AMKR CPA Worker。"
    footer={<>
      <Button disabled={saving} onClick={close}>取消</Button>
      {revision && <Button variant="primary" disabled={!valid} loading={saving} onClick={() => void create()}>创建实例</Button>}
    </>}>
    {!revision ? <Banner tone="info">当前无法创建。请确认服务版本支持托管、已设置主密钥并从本机打开管理页。</Banner> : (
      <div className="space-y-4">
        {error && <Banner tone="critical">{error}</Banner>}
        <Field label="实例 ID" required hint="1–64 个小写英文字母、数字或连字符。" error={id && !valid ? "实例 ID 格式不正确。" : undefined}>
          <Input value={id} disabled={saving} onChange={(e) => setId(e.target.value)} placeholder="claude-main" />
        </Field>
        <Field label="显示名称"><Input value={label} disabled={saving} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用实例 ID" /></Field>
        <Checkbox label="下次随 AMKR 启动" checked={autoStart} disabled={saving} onCheckedChange={setAutoStart}
          description="创建后保持停止，可在实例卡片手动启动。" />
        <Checkbox label="同时创建同名供应商" checked={bindProvider} disabled={saving} onCheckedChange={setBindProvider}
          description="推理密钥按供应商权限可见，默认停用，启动后请到供应商页启用。同名供应商已存在时创建失败。不勾选可稍后从本机配置读取密钥自行绑定。" />
        <p className="text-meta text-ink-3">AMKR 自动分配本机端口和密钥，不启用用量采集，不创建模型或修改选路。推理前还需接入账号并配置模型。</p>
      </div>
    )}
  </Dialog>;
}
