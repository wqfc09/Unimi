import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { ArrowUpRight, Search, X } from "lucide-react";
import { useNavigate } from "react-router";
import { useOperationCatalog } from "../api/operationCatalog";
import { OpErrorView } from "./OpErrorView";
import { Button } from "./ui/button";
import { Input } from "./ui/input";

export function CommandPalette() {
  const dialog = useRef<HTMLDialogElement>(null);
  const search = useRef<HTMLInputElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const previousFocus = useRef<HTMLElement | null>(null);
  const navigate = useNavigate();
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const catalog = useOperationCatalog(query, open);
  const definitions = catalog.data ?? [];

  function openPalette() {
    if (!dialog.current || dialog.current.open) return;
    previousFocus.current = document.activeElement instanceof HTMLElement ? document.activeElement : trigger.current;
    setQuery("");
    setOpen(true);
    dialog.current.showModal();
    search.current?.focus();
  }

  useEffect(() => {
    function onShortcut(event: globalThis.KeyboardEvent) {
      if (event.key.toLowerCase() !== "k" || !(event.metaKey || event.ctrlKey) || event.altKey || event.shiftKey || event.isComposing) return;
      event.preventDefault();
      openPalette();
    }
    window.addEventListener("keydown", onShortcut);
    return () => window.removeEventListener("keydown", onShortcut);
  }, []);

  function closePalette() {
    setOpen(false);
    previousFocus.current?.focus();
  }

  function choose(name: string) {
    previousFocus.current = null;
    dialog.current?.close();
    navigate(`/console?${new URLSearchParams({ operation: name })}`);
  }

  function onSearchKey(event: KeyboardEvent<HTMLDialogElement>) {
    if (event.nativeEvent.isComposing) return;
    const options = Array.from(dialog.current?.querySelectorAll<HTMLButtonElement>("[data-command-result]") ?? []);
    const active = options.findIndex((button) => button === event.target);
    if (event.key === "Enter" && event.target === search.current && definitions[0]) {
      event.preventDefault();
      choose(definitions[0].name);
    } else if (options.length && (active >= 0 || event.target === search.current) && ["ArrowDown", "ArrowUp"].includes(event.key)) {
      event.preventDefault();
      const next = event.key === "ArrowDown" ? active + 1 : active - 1;
      if (next < 0) search.current?.focus();
      else options[Math.min(next, options.length - 1)]?.focus();
    }
  }

  return (
    <>
      <Button ref={trigger} type="button" onClick={openPalette} variant="ghost" aria-label="搜索操作" aria-keyshortcuts="Control+K Meta+K" className="size-10 px-0 sm:w-auto sm:px-2.5">
        <Search aria-hidden="true" />
        <span className="hidden sm:inline">搜索操作</span>
      </Button>
      <dialog
        ref={dialog}
        onClose={closePalette}
        onKeyDown={onSearchKey}
        aria-labelledby="command-palette-title"
        className="fixed inset-x-0 top-[12dvh] bottom-auto m-0 mx-auto max-h-[75dvh] w-[min(calc(100%-2rem),36rem)] max-w-none overflow-hidden rounded-xl border bg-card p-0 text-foreground shadow-xl backdrop:bg-black/40"
      >
        <header className="px-4 pt-3 sm:px-5">
          <div className="flex items-center justify-between gap-3">
            <h2 id="command-palette-title" className="text-lg font-semibold">搜索操作</h2>
            <Button type="button" aria-label="关闭命令面板" variant="ghost" size="icon" onClick={() => dialog.current?.close()}><X aria-hidden="true" /></Button>
          </div>
          <div className="relative mt-2 mb-4">
            <Search size={16} aria-hidden="true" className="pointer-events-none absolute top-3.5 left-3 text-muted-foreground" />
            <Input ref={search} aria-label="按名称或说明搜索操作" value={query} onChange={(event) => setQuery(event.target.value)} placeholder="例如 work.status" className="h-11 pl-9" />
          </div>
        </header>
        <div className="max-h-[min(50dvh,24rem)] overflow-y-auto border-t">
          {catalog.isPending && <p role="status" className="px-4 py-3 text-sm text-muted-foreground">读取操作目录…</p>}
          {catalog.isError && <div className="p-4"><OpErrorView error={catalog.error} /></div>}
          {catalog.isSuccess && definitions.length === 0 && <p role="status" className="px-4 py-3 text-sm text-muted-foreground">没有匹配的操作。</p>}
          {definitions.length > 0 && (
            <ul aria-label="匹配操作" className="divide-y">
              {definitions.map((definition) => (
                <li key={definition.name}>
                  <Button data-command-result type="button" variant="ghost" onClick={() => choose(definition.name)} className="h-auto min-h-11 w-full justify-between rounded-none px-4 py-2 text-left whitespace-normal focus-visible:ring-inset sm:px-5">
                    <span className="min-w-0">
                      <span className="block font-mono break-all">{definition.name}</span>
                      {(definition.summary ?? definition.description ?? definition.doc) && <span className="mt-0.5 block text-xs font-normal text-muted-foreground">{definition.summary ?? definition.description ?? definition.doc}</span>}
                    </span>
                    <ArrowUpRight aria-hidden="true" className="text-muted-foreground" />
                  </Button>
                </li>
              ))}
            </ul>
          )}
        </div>
      </dialog>
    </>
  );
}
