export function PlannedPage({ title, what }: { title: string; what: string }) {
  return (
    <section>
      <h1 className="text-[22px] font-semibold tracking-tight">{title}</h1>
      <p className="mt-3 text-sm text-muted-foreground">{what}</p>
    </section>
  );
}
