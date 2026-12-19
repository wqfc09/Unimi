import { useEffect, useRef, useState, type FormEvent } from "react";
import { useMutation } from "@tanstack/react-query";
import { ArrowUpRight, Search, SquareTerminal } from "lucide-react";
import { Link, useLocation, useSearchParams } from "react-router";
import { OpFailure } from "../api/client";
import { useOperationCatalog } from "../api/operationCatalog";
import type { OpResult } from "../api/contract";
import { createActionInvoker, isUnknownOutcome, schemaOf, type InputProperty, type OperationDefinition } from "../api/operations";
import { OpErrorView } from "../components/OpErrorView";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Textarea } from "../components/ui/textarea";
import { cn } from "../lib/cn";

export function ConsolePage() {
  const [search] = useSearchParams();
  const location = useLocation();
  return <OperationConsole key={location.key} initialOperation={search.get("operation") ?? ""} />;
}

function OperationConsole({ initialOperation }: { initialOperation: string }) {
  const [query, setQuery] = useState(initialOperation);
  const [chosen, setChosen] = useState<OperationDefinition>();
  const catalog = useOperationCatalog(query);
  const initial = useOperationCatalog(initialOperation, !!initialOperation);
  const definitions = catalog.data ?? [];
  const selected = chosen ?? initial.data?.find((definition) => definition.name === initialOperation);

  return (
    <div className="space-y-6">
      <h1 className="text-[22px] font-semibold tracking-tight">操作台</h1>
      <div className="relative max-w-lg">
        <Search size={17} aria-hidden="true" className="pointer-events-none absolute top-3.5 left-3 text-muted-foreground" />
        <Input aria-label="搜索操作" value={query} onChange={(event) => setQuery(event.target.value)} placeholder="搜索操作，例如 work.status" className="h-11 bg-card pl-9" />
      </div>
      {catalog.isPending && <p role="status" className="text-sm text-muted-foreground">读取操作目录…</p>}
      {catalog.isError && <OpErrorView error={catalog.error} />}
      {catalog.isSuccess && definitions.length === 0 && <p className="text-sm text-muted-foreground">没有匹配的操作。</p>}
      <div className="min-w-0 border-y lg:grid lg:grid-cols-[minmax(13rem,0.75fr)_minmax(0,1.25fr)]">
        {definitions.length > 0 && (
          <ul aria-label="可用操作" className="max-h-56 divide-y overflow-y-auto lg:max-h-[min(65vh,48rem)]">
            {definitions.map((definition) => (
              <li key={definition.name}>
                <button
                  type="button"
                  onClick={() => setChosen(definition)}
                  aria-pressed={selected?.name === definition.name}
                  className={cn("block min-h-12 w-full border-l-2 border-transparent px-3 py-2 text-left focus-visible:outline-offset-[-2px]", selected?.name === definition.name ? "border-primary bg-background text-primary" : "hover:bg-background")}
                >
                  <span className="font-mono text-sm break-all">{definition.name}</span>
                  {(definition.summary ?? definition.description ?? definition.doc) && <span className="mt-0.5 block text-xs text-muted-foreground">{definition.summary ?? definition.description ?? definition.doc}</span>}
                </button>
              </li>
            ))}
          </ul>
        )}
        {selected ? <OperationForm key={selected.name} definition={selected} focusOnOpen={!chosen && initialOperation === selected.name} /> : definitions.length > 0 && (
          <div className="flex min-h-24 items-center gap-3 border-t px-4 text-sm text-muted-foreground lg:border-t-0 lg:border-l lg:px-6">
            <SquareTerminal size={17} aria-hidden="true" />选择一项操作
          </div>
        )}
      </div>
    </div>
  );
}

function OperationForm({ definition, focusOnOpen }: { definition: OperationDefinition; focusOnOpen: boolean }) {
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => { if (focusOnOpen) heading.current?.focus(); }, [focusOnOpen]);
  const schema = schemaOf(definition);
  const [raw, setRaw] = useState<Record<string, string>>({});
  const [inputError, setInputError] = useState("");
  const [action] = useState(createActionInvoker);
  const mutation = useMutation({ mutationFn: (args: Record<string, unknown>) => action(definition.name, args, definition.risk) });
  const unknown = isUnknownOutcome(mutation.data);
  function submit(event: FormEvent) {
    event.preventDefault();
    if (mutation.isPending || unknown) return;
    setInputError("");
    const args: Record<string, unknown> = {};
    for (const [name, property] of Object.entries(schema.properties ?? {})) {
      const value = raw[name];
      if (value === undefined || (value === "" && !schema.required?.includes(name))) continue;
      const type = fieldType(property);
      if (property.enum || type === "boolean" || type === "integer" || type === "number" || type === "json") {
        try {
          args[name] = JSON.parse(value);
        } catch {
          setInputError(`${property.title ?? name} 的值格式有误。`);
          return;
        }
      } else {
        args[name] = value;
      }
    }
    mutation.mutate(args);
  }

  return (
    <section className="min-w-0 border-t py-5 lg:border-t-0 lg:border-l lg:px-6" aria-labelledby="operation-heading">
      <h2 id="operation-heading" ref={heading} tabIndex={-1} className="font-mono text-base font-semibold break-all">{definition.name}</h2>
      <form onSubmit={submit} className="mt-4 space-y-4">
        {Object.entries(schema.properties ?? {}).map(([name, property]) => (
          <SchemaField key={name} name={name} property={property} value={raw[name] ?? ""} onChange={(value) => setRaw((current) => ({ ...current, [name]: value }))} required={schema.required?.includes(name) ?? false} />
        ))}
        {inputError && <p role="alert" className="text-sm text-destructive">{inputError}</p>}
        <Button type="submit" disabled={mutation.isPending || unknown} className="min-h-10">{mutation.isPending ? "执行中…" : "执行"}</Button>
      </form>
      {mutation.error && <div className="mt-4"><OpErrorView error={mutation.error} /></div>}
      {mutation.data && <ResultView result={mutation.data} workMode={definition.mode === "work"} />}
    </section>
  );
}

function fieldType(property: InputProperty) {
  if (Array.isArray(property.type)) return "json";
  return property.type === "boolean" || property.type === "integer" || property.type === "number" || property.type === "string" ? property.type : "json";
}

function SchemaField({ name, property, value, required, onChange }: { name: string; property: InputProperty; value: string; required: boolean; onChange: (value: string) => void }) {
  const type = fieldType(property);
  const label = property.title ?? name;
  const hint = property.description ?? property.doc;
  const options = property.enum ?? (type === "boolean" ? [true, false] : undefined);
  const numeric = type === "integer" || type === "number";
  const placeholder = property.default === undefined ? undefined : String(property.default);
  return (
    <label className="block text-sm">
      <span className="font-medium">{label}{required && <span aria-hidden="true" className="text-destructive"> *</span>}</span>
      {hint && <span className="mt-0.5 block text-xs leading-5 text-muted-foreground">{hint}</span>}
      {options ? (
        <select value={value} onChange={(event) => onChange(event.target.value)} required={required} className="mt-1.5 h-10 w-full rounded-md border bg-card px-3 text-sm">
          <option value="">{placeholder ?? "请选择"}</option>
          {options.map((option) => <option key={JSON.stringify(option)} value={JSON.stringify(option)}>{String(option)}</option>)}
        </select>
      ) : type === "json" ? (
        <Textarea value={value} onChange={(event) => onChange(event.target.value)} required={required} placeholder={placeholder ?? "JSON"} className="mt-1.5 min-h-20 font-mono" />
      ) : (
        <Input value={value} onChange={(event) => onChange(event.target.value)} required={required} type={numeric ? "number" : "text"} min={property.minimum} max={property.maximum} step={type === "number" ? "any" : undefined} pattern={type === "string" ? property.pattern : undefined} placeholder={placeholder} className="mt-1.5 h-10" />
      )}
    </label>
  );
}

function ResultView({ result, workMode }: { result: OpResult; workMode: boolean }) {
  const work = (result.data as { work?: string } | undefined)?.work;
  if (isUnknownOutcome(result)) return (
    <section role="status" className="mt-4 border-l-2 border-wait pl-3 text-sm text-wait">
      <p>等待对账。{result.error?.message}</p>
      {work && <Link to={`/work?work=${encodeURIComponent(work)}`} className="mt-2 inline-block underline">查看任务状态</Link>}
      {!work && result.op && <Link to={`/work?op=${encodeURIComponent(result.op)}`} className="mt-2 inline-block underline">查看操作记录</Link>}
    </section>
  );
  if (result.error) return <div className="mt-4"><OpErrorView error={new OpFailure(result)} /></div>;
  return (
    <section aria-label="执行结果" className="mt-5">
      {workMode && work && <Button variant="outline" asChild><Link to={`/work?work=${encodeURIComponent(work)}`}>查看任务<ArrowUpRight aria-hidden="true" /></Link></Button>}
      <pre className="mt-3 max-h-72 overflow-auto rounded-md bg-background p-3 text-xs">{JSON.stringify(result.data ?? result, null, 2)}</pre>
    </section>
  );
}
