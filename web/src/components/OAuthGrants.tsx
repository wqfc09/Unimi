import { useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { listOAuthGrants, revokeOAuthGrant, type OAuthGrant } from "../api/client";
import { OpErrorView } from "./OpErrorView";
import { Button } from "./ui/button";

const queryKey = ["oauth", "grants"];

export function OAuthGrants() {
  const queries = useQueryClient();
  const heading = useRef<HTMLHeadingElement>(null);
  const [selected, setSelected] = useState<OAuthGrant>();
  const [revoked, setRevoked] = useState("");
  const list = useQuery({ queryKey, queryFn: ({ signal }) => listOAuthGrants(signal) });
  const revoke = useMutation({
    mutationFn: (grant: OAuthGrant) => revokeOAuthGrant(grant.id),
    onSuccess: async (_, grant) => {
      queries.setQueryData<OAuthGrant[]>(queryKey, (grants) => grants?.filter(({ id }) => id !== grant.id));
      setSelected(undefined);
      setRevoked(grant.client_label);
      heading.current?.focus();
      await queries.invalidateQueries({ queryKey });
    },
  });

  return (
    <section aria-labelledby="oauth-grants-heading">
      <h2 id="oauth-grants-heading" ref={heading} tabIndex={-1} className="text-lg font-semibold">已连接的 MCP 客户端</h2>
      {revoked && <p role="status" className="mt-2 text-sm text-ok">已撤销 {revoked} 的授权。</p>}
      {list.isPending && <p role="status" className="mt-3 text-sm text-muted-foreground">读取客户端连接…</p>}
      {list.isError && (
        <div className="mt-3 space-y-2">
          <OpErrorView error={list.error} />
          <Button type="button" variant="outline" disabled={list.isFetching} onClick={() => void list.refetch()}>重新读取</Button>
        </div>
      )}
      {list.isSuccess && list.data.length === 0 && <p className="mt-3 border-y py-4 text-sm text-muted-foreground">暂无 MCP 客户端授权。</p>}
      {list.data && list.data.length > 0 && (
        <ul aria-label="MCP 客户端授权" className="mt-3 divide-y border-y">
          {list.data.map((grant) => (
            <GrantRow
              key={grant.id}
              grant={grant}
              selected={selected?.id === grant.id}
              pending={revoke.isPending}
              error={selected?.id === grant.id ? revoke.error : undefined}
              onSelect={() => {
                revoke.reset();
                setRevoked("");
                setSelected(grant);
              }}
              onCancel={() => setSelected(undefined)}
              onRevoke={() => {
                if (!revoke.isPending) revoke.mutate(grant);
              }}
            />
          ))}
        </ul>
      )}
    </section>
  );
}

function GrantRow({ grant, selected, pending, error, onSelect, onCancel, onRevoke }: {
  grant: OAuthGrant;
  selected: boolean;
  pending: boolean;
  error: unknown;
  onSelect: () => void;
  onCancel: () => void;
  onRevoke: () => void;
}) {
  const cancel = useRef<HTMLButtonElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const created = new Date(grant.created_at * 1000);
  const expires = new Date(grant.expires_at * 1000);
  return (
    <li className="py-3">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0">
          <h3 className="text-sm font-medium break-words">{grant.client_label}</h3>
          <p className="mt-1 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
            <span>连接于 <time dateTime={created.toISOString()}>{created.toLocaleString()}</time></span>
            <span>到期于 <time dateTime={expires.toISOString()}>{expires.toLocaleString()}</time></span>
          </p>
        </div>
        <Button ref={button} type="button" variant="outline" size="sm" disabled={pending} aria-expanded={selected} onClick={() => {
          onSelect();
          requestAnimationFrame(() => cancel.current?.focus());
        }}>撤销</Button>
      </div>
      {selected && (
        <div role="group" aria-label={`撤销 ${grant.client_label} 的授权`} className="mt-3 space-y-2 border-l-2 border-destructive/50 pl-3">
          <p className="text-sm">撤销后，{grant.client_label} 需要重新授权才能访问。</p>
          <div className="flex flex-wrap gap-2">
            <Button ref={cancel} type="button" variant="outline" disabled={pending} onClick={() => {
              onCancel();
              button.current?.focus();
            }}>取消</Button>
            <Button type="button" variant="destructive" disabled={pending} onClick={onRevoke}>{pending ? "正在撤销…" : "确认撤销"}</Button>
          </div>
          {error ? <OpErrorView error={error} /> : null}
        </div>
      )}
    </li>
  );
}
