import { Box, Terminal } from "lucide-react";

export function LoginPage() {
  return (
    <main className="flex min-h-dvh items-center justify-center p-5 sm:p-10">
      <section className="w-full max-w-lg rounded-xl border bg-card p-6 sm:p-10" aria-labelledby="login-heading">
        <span className="grid size-10 place-items-center rounded-lg bg-primary text-primary-foreground"><Box size={23} strokeWidth={1.8} aria-hidden="true" /></span>
        <h1 id="login-heading" className="mt-5 text-[22px] font-semibold tracking-tight">登录 Unimi</h1>
        <p className="mt-3 text-sm leading-6 text-muted-foreground">在运行 Unimi 的机器上生成一次性登录链接，在此浏览器打开。链接有效期为 10 分钟。</p>
        <div className="mt-6 flex items-start gap-3 rounded-md bg-background px-3 py-3 font-mono text-sm shadow-none">
          <Terminal size={17} aria-hidden="true" className="mt-0.5 shrink-0 text-primary" />
          <code className="break-words">unimi --home ~/.unimi client login-link</code>
        </div>
      </section>
    </main>
  );
}
