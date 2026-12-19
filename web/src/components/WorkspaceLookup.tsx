import { useState, type FormEvent } from "react";
import { Search } from "lucide-react";
import { Button, Input } from "@suite-ui/react";

export function WorkspaceLookup({ workspace, onLookup }: { workspace: string; onLookup: (workspace: string) => void }) {
  const [input, setInput] = useState(workspace);
  function submit(event: FormEvent) {
    event.preventDefault();
    if (input.trim()) onLookup(input.trim());
  }

  return (
    <form onSubmit={submit} className="max-w-lg">
      <label htmlFor="workspace-reference" className="text-sm font-medium">工作区编号</label>
      <div className="mt-1.5 flex gap-2">
        <Input id="workspace-reference" required value={input} onChange={(event) => setInput(event.target.value)} placeholder="ws_…" className="h-11 min-w-0 flex-1 font-mono" />
        <Button variant={workspace ? "outline" : "primary"} type="submit" className="h-11"><Search size={16} aria-hidden="true" />打开工作区</Button>
      </div>
    </form>
  );
}
