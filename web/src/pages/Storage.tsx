import { useQuery } from "@tanstack/react-query";
import { Link, useSearchParams } from "react-router";
import { read } from "../api/client";
import { OpErrorView } from "../components/OpErrorView";
import { WorkspaceLookup } from "../components/WorkspaceLookup";
import { Badge } from "../components/ui/badge";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../components/ui/table";

interface Snapshot {
  snapshot: string;
  base: string | null;
  created_at: number;
  locations: Array<{
    location: string; state: string; bytes_done: number | null; bytes_total: number | null;
    work: string | null; reason: string | null; verified_at: number | null;
  }>;
}

const locationStates: Record<string, string> = {
  present: "已存放", verified: "已验证", uploading: "上传中", failed: "失败",
  pending: "待回传", missing: "缺失", unknown: "待核实",
};
const byteFormat = new Intl.NumberFormat(undefined, { style: "unit", unit: "byte", notation: "compact" });

export function StoragePage() {
  const [search, setSearch] = useSearchParams();
  const workspace = search.get("workspace") ?? "";
  return (
    <div className="space-y-6">
      <h1 className="text-[22px] font-semibold tracking-tight">存储</h1>
      <WorkspaceLookup key={workspace} workspace={workspace} onLookup={(value) => setSearch({ workspace: value })} />
      {workspace && <SnapshotHistory workspace={workspace} />}
    </div>
  );
}

function SnapshotHistory({ workspace }: { workspace: string }) {
  const history = useQuery({
    queryKey: ["op", "snapshot.list", workspace],
    queryFn: ({ signal }) => read<Snapshot[]>("snapshot.list", { workspace }, signal),
  });
  return (
    <section aria-labelledby="snapshot-heading">
      <h2 id="snapshot-heading" className="mb-3 text-base font-semibold">快照时间线</h2>
      {history.isPending && <p role="status" className="text-sm text-muted-foreground">读取快照…</p>}
      {history.isError && <OpErrorView error={history.error} />}
      {history.isSuccess && history.data.length === 0 && <p className="border-y py-5 text-sm text-muted-foreground">此工作区暂无快照。</p>}
      {history.isSuccess && history.data.length > 0 && (
        <ol className="divide-y border-y">
          {history.data.slice().reverse().map((snapshot) => (
            <li key={snapshot.snapshot} className="grid min-w-0 gap-4 py-4 lg:grid-cols-[minmax(0,0.7fr)_minmax(0,1.3fr)]">
              <div className="min-w-0">
                <h3 className="font-mono text-sm font-semibold break-all">{snapshot.snapshot}</h3>
                <p className="mt-1 text-xs text-muted-foreground">{new Date(snapshot.created_at).toLocaleString()}</p>
                {snapshot.base && <p className="mt-1 text-xs break-all text-muted-foreground">基线 <span className="font-mono">{snapshot.base}</span></p>}
              </div>
              {snapshot.locations.length === 0 ? <p className="text-sm text-muted-foreground">暂无位置记录。</p> : (
                <Table aria-label="快照位置">
                  <TableHeader><TableRow className="hover:bg-transparent"><TableHead scope="col">位置</TableHead><TableHead scope="col">状态</TableHead><TableHead scope="col">回传</TableHead></TableRow></TableHeader>
                  <TableBody>
                    {snapshot.locations.map((location) => (
                      <TableRow key={location.location}>
                        <TableCell className="font-mono whitespace-normal break-all">{location.location}</TableCell>
                        <TableCell className="whitespace-normal">
                          <Badge variant="outline">{locationStates[location.state] ?? location.state}</Badge>
                          {location.reason && <p className="mt-1 text-xs break-all text-muted-foreground">{location.reason}</p>}
                        </TableCell>
                        <TableCell>
                          {location.bytes_done !== null && <p className="mb-1 text-xs">{byteFormat.format(location.bytes_done)}{location.bytes_total !== null && ` / ${byteFormat.format(location.bytes_total)}`}</p>}
                          {location.work ? <Link to={`/work?work=${encodeURIComponent(location.work)}`} className="text-xs text-primary underline-offset-4 hover:underline">查看任务</Link> : "—"}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              )}
            </li>
          ))}
        </ol>
      )}
    </section>
  );
}
