import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api";
import { errorText } from "@/lib/format";
import { queryKeys } from "@/lib/query-keys";
import type { CPAInstance } from "@/lib/types";
import { Banner } from "@/components/ui/Banner";
import { Button } from "@/components/ui/Button";
import { useConfirm } from "@/components/ui/ConfirmProvider";
import { Field } from "@/components/ui/Field";
import { Input } from "@/components/ui/Input";
import { Sheet } from "@/components/ui/Sheet";
import { Skeleton } from "@/components/ui/Skeleton";
import { Switch } from "@/components/ui/Switch";

interface Row {
  id: string;
  worker: boolean;
  label: string;
  base_url: string;
  management_key: string;
  collect_usage: boolean;
}

function normalizeInstances(value: unknown): Row[] {
  if (!value || typeof value !== "object") return [];
  const array = Array.isArray(value);
  return Object.entries(value).map(([id, raw]) => {
    const item = raw as CPAInstance | null;
    return {
      id: array ? String(item?.id ?? "") : id,
      worker: item?.worker === true,
      label: String(item?.label ?? ""),
      base_url: String(item?.base_url ?? ""),
      management_key: item?.worker === true ? "" : String(item?.management_key ?? ""),
      collect_usage: item?.collect_usage === true,
    };
  });
}

// 清单含外部管理密钥，只在打开抽屉时读取；关闭即销毁，不进查询缓存或 60 秒刷新链路。
export function InstanceManager({ close }: { close: () => void }) {
  const client = useQueryClient();
  const confirm = useConfirm();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [rows, setRows] = useState<Row[]>([]);
  const [revision, setRevision] = useState("");
  const [collecting, setCollecting] = useState(new Map<string, string>());
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    let closed = false;
    void api.cpaInstances().then((listed) => {
      if (closed) return;
      const draft = normalizeInstances(listed.instances);
      setRevision(listed.config_revision ?? "");
      setCollecting(new Map(draft.filter((row) => row.collect_usage).map((row) => [row.id, row.base_url])));
      setRows(draft);
    }).catch((cause) => {
      if (!closed) setError(errorText(cause));
    }).finally(() => {
      if (!closed) setLoading(false);
    });
    return () => { closed = true; };
  }, []);

  function edit(index: number, patch: Partial<Row>) {
    setRows((current) => current.map((item, i) => i === index ? { ...item, ...patch } : item));
  }

  async function save() {
    if (saving || !revision) return;
    const object: Record<string, CPAInstance> = Object.create(null);
    for (const row of rows) {
      const id = row.id.trim();
      if (!id) return setError("实例 ID 不能为空。");
      if (object[id]) return setError(`实例 ID 重复：${id}`);
      object[id] = {
        ...(row.worker ? { worker: true } : { management_key: row.management_key.trim() }),
        label: row.label.trim(), base_url: row.base_url.trim(), collect_usage: row.collect_usage,
      };
    }
    const starting = Object.entries(object).filter(([id, row]) => !row.worker && row.collect_usage && collecting.get(id) !== row.base_url);
    if (starting.length && !await confirm({
      title: "开启逐账号用量采集？",
      message: `实例 ${starting.map(([id]) => id).join("、")} 的用量事件读取后会从 CPA 队列移除。请确保 AMKR 独占该队列，否则其他统计工具会漏记。`,
      confirmLabel: "开启并保存", danger: true,
    })) return;
    setSaving(true);
    setError("");
    try {
      await api.saveCPAInstances(revision, object);
      close();
      toast.success("实例已保存。");
      // 删除实例会连带清理账号级冻结策略，两个视图都需刷新。
      void client.invalidateQueries({ queryKey: queryKeys.cpaAccounts() });
      void client.invalidateQueries({ queryKey: queryKeys.settings() });
    } catch (cause) {
      setError(cause instanceof ApiError && cause.status === 409
        ? "配置已被其它改动更新，请重新打开本窗口后再保存。" : errorText(cause));
      setSaving(false);
    }
  }

  return (
    <Sheet open onOpenChange={(open) => { if (!open && !saving) close(); }} title="管理 CPA 实例"
      subtitle="管理密钥用于访问 CPA 管理面，不是模型调用 Key。" width="lg"
      footer={<>
        <Button variant="secondary" disabled={saving} onClick={close}>取消</Button>
        <Button variant="primary" loading={saving} disabled={loading || !revision} onClick={() => void save()}>保存</Button>
      </>}>
      {loading ? <Skeleton variant="table" /> : (
        <div className="space-y-3">
          {error && <Banner tone="critical">{error}</Banner>}
          {!rows.length && !error && <Banner tone="info">还没有实例。填一个 CPA 的地址与管理密钥，保存后看板就会列出它的账号。</Banner>}
          {rows.map((row, index) => (
            <div key={index} className="instance-editor space-y-2 rounded-control border border-rule p-3">
              {row.worker && <p className="text-meta text-ink-3">本机托管 · 实例 ID、地址和管理密钥仅可在本机配置文件中修改，移除实例也需在本机操作。</p>}
              <div className="grid gap-2 sm:grid-cols-2">
                <Field label="实例 ID"><Input disabled={row.worker} value={row.id} placeholder="cpa-a" onChange={(e) => edit(index, { id: e.target.value })} /></Field>
                <Field label="名称"><Input value={row.label} placeholder="主力 CPA" onChange={(e) => edit(index, { label: e.target.value })} /></Field>
                <Field label="地址"><Input disabled={row.worker} value={row.base_url} placeholder="http://127.0.0.1:8317" onChange={(e) => edit(index, { base_url: e.target.value })} /></Field>
                {!row.worker && <Field label="管理密钥"><Input type="password" autoComplete="off" value={row.management_key} onChange={(e) => edit(index, { management_key: e.target.value })} /></Field>}
              </div>
              <Switch label="逐账号用量采集" checked={row.collect_usage}
                description={row.worker ? "由 SDK 直接回传用量，不读取 CPA 队列。" : "读取后从 CPA 队列移除事件，需由 AMKR 独占队列。"}
                onCheckedChange={(collect_usage) => edit(index, { collect_usage })} />
              {!row.worker && <Button size="sm" variant="ghost" onClick={() => setRows(rows.filter((_, i) => i !== index))}>移除</Button>}
            </div>
          ))}
          <Button size="sm" variant="secondary" disabled={!revision}
            onClick={() => setRows([...rows, { id: "", label: "", base_url: "", management_key: "", worker: false, collect_usage: false }])}>
            添加实例
          </Button>
        </div>
      )}
    </Sheet>
  );
}
