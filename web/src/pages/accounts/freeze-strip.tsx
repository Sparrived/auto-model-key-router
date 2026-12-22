// 全来源冻结快速处置条：在「账号资源」顶部统一列出全部被冻结的 Key（CPA 实例 + 直接订阅 + 普通 Key），
// 也可在「订阅管理」单实例内复用。任何冻结 1 键直达解冻，修复旧版账号页看得到计数却无法解冻 CPA Key 的断层。

import { useState } from "react";
import { ChevronDown, ChevronUp, ShieldAlert } from "lucide-react";
import { cn } from "@/lib/cn";
import {
  freezeLookupKey,
  freezeReasonText,
  freezeResetCountdown,
  freezeTriggerText,
} from "@/lib/quota-freeze";
import type { QuotaFreeze } from "@/lib/types";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";

export interface FreezeStripProps {
  freezes: QuotaFreeze[];
  now: number;
  releasingKey: string | null;
  onRelease: (freeze: Pick<QuotaFreeze, "provider_id" | "key_name">) => void;
  title?: string;
  defaultOpen?: boolean;
  className?: string;
}

export function FreezeStrip({
  freezes,
  now,
  releasingKey,
  onRelease,
  title,
  defaultOpen = true,
  className,
}: FreezeStripProps) {
  const [open, setOpen] = useState(defaultOpen);
  if (!freezes.length) return null;

  const hasHard = freezes.some((item) => item.trigger !== "threshold");
  const toneBorder = hasHard ? "border-critical/40 bg-critical-bg/70" : "border-warn/45 bg-warn-bg/70";
  const toneTitle = hasHard ? "text-critical-ink" : "text-warn-ink";

  return (
    <section
      role="status"
      aria-label="当前冻结的 Key"
      className={cn("overflow-hidden rounded-panel border", toneBorder, className)}
    >
      <div className="flex items-center justify-between gap-3 px-3.5 py-2">
        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          className={cn("flex min-w-0 flex-1 items-center gap-2 text-left text-meta font-semibold", toneTitle)}
        >
          <ShieldAlert aria-hidden className="size-4 shrink-0" />
          <span className="truncate">
            {title ?? `${freezes.length} 把上游 Key 正在冻结中（已退出 AMKR 选路）`}
          </span>
        </button>
        <Button
          size="sm"
          variant="ghost"
          onClick={() => setOpen((v) => !v)}
          trailingIcon={open ? <ChevronUp aria-hidden className="size-3.5" /> : <ChevronDown aria-hidden className="size-3.5" />}
        >
          {open ? "收起" : "展开处置"}
        </Button>
      </div>

      {open ? (
        <ul className="divide-y divide-rule border-t border-rule bg-panel/90">
          {freezes.map((freeze) => {
            const id = freezeLookupKey(freeze.provider_id, freeze.key_name);
            const isThreshold = freeze.trigger === "threshold";
            const countdown = freezeResetCountdown(freeze, now);
            return (
              <li key={id} className="flex flex-wrap items-center gap-x-3 gap-y-1.5 px-3.5 py-2 text-meta">
                <Badge tone={isThreshold ? "warn" : "critical"} dot>
                  {freezeTriggerText(freeze)}
                </Badge>
                <span className="font-mono text-[12px] font-medium text-ink">
                  {freeze.provider_id} · {freeze.key_name}
                </span>
                <span className="min-w-0 flex-1 truncate text-ink-2" title={freezeReasonText(freeze)}>
                  {freezeReasonText(freeze)}
                </span>
                {countdown ? (
                  <span className="shrink-0 font-mono text-[11px] text-ink-3">{countdown}</span>
                ) : null}
                <Button
                  size="sm"
                  variant="secondary"
                  loading={releasingKey === id}
                  onClick={() => onRelease(freeze)}
                >
                  解除冻结
                </Button>
              </li>
            );
          })}
        </ul>
      ) : null}
    </section>
  );
}
