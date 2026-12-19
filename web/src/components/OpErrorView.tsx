import { CircleAlert } from "lucide-react";
import type { OpError, Suggestion } from "../api/contract";
import { OpFailure, TransportError } from "../api/client";
import { Alert, AlertDescription } from "./ui/alert";
import { Button } from "./ui/button";

// next_actions 只在用户选择时提交。
export function OpErrorView({ error, onAction }: { error: unknown; onAction?: (action: Suggestion) => void }) {
  let detail: OpError | undefined;
  let actions: Suggestion[] = [];
  if (error instanceof OpFailure) {
    detail = error.result.error;
    actions = [...(error.result.next_actions ?? []), ...(error.result.error?.next_actions ?? [])];
  } else if (error instanceof TransportError) {
    detail = error.detail;
  }
  return (
    <Alert variant="destructive" className="border-destructive/40">
      <CircleAlert aria-hidden="true" />
      <AlertDescription className="min-w-0">
        <p className="break-words">{detail?.message ?? (error instanceof Error ? error.message : "请求失败")}</p>
        {detail?.reason && <p className="font-mono text-xs break-all text-muted-foreground">{detail.reason}</p>}
        {actions.length > 0 && (
          <ul className="mt-1 w-full space-y-1">
            {actions.map((action) => (
              <li key={action.op + action.why} className="break-words">
                {onAction ? <Button type="button" variant="link" onClick={() => onAction(action)} className="h-auto min-h-8 px-0 whitespace-normal">{action.why || action.op}</Button> : <p className="text-muted-foreground">{action.why || action.op}</p>}
              </li>
            ))}
          </ul>
        )}
      </AlertDescription>
    </Alert>
  );
}
