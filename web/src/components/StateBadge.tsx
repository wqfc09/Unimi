import type { WorkState } from "../api/contract";
import { Badge } from "./ui/badge";
import { cn } from "../lib/cn";

// Work 状态的展示（frontend-design-plan 4.2）：cancel_requested 与 cancelled 分开；unknown 显示“等待对账”。
const label: Record<WorkState, string> = {
  accepted: "已接受",
  preparing: "准备中",
  waiting_approval: "等你批准",
  running: "运行中",
  cancel_requested: "已请求停止",
  succeeded: "已完成",
  failed: "失败",
  cancelled: "已停止",
  unknown: "等待对账",
};

const tone: Record<WorkState, string> = {
  accepted: "text-muted-foreground border-border",
  preparing: "text-muted-foreground border-border",
  waiting_approval: "text-wait border-wait/50",
  running: "text-primary border-primary/50",
  cancel_requested: "text-wait border-wait/50",
  succeeded: "text-ok border-ok/50",
  failed: "text-destructive border-destructive/50",
  cancelled: "text-muted-foreground border-border",
  unknown: "text-wait border-wait/50",
};

export function StateBadge({ state }: { state: WorkState }) {
  return <Badge variant="outline" className={cn("rounded-md", tone[state] ?? tone.unknown)}>{label[state] ?? state}</Badge>;
}

export function ReadyBadge({ ready }: { ready: boolean }) {
  return (
    <span className={cn("inline-flex items-center gap-1.5 text-sm", ready ? "text-ok" : "text-wait")}>
      <span aria-hidden className={cn("size-1.5 rounded-full", ready ? "bg-ok" : "bg-wait")} />
      {ready ? "可用" : "不可用"}
    </span>
  );
}
