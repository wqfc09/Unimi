// 插件 UI 贡献（0088、spec/composition.md）。外壳加载前再校验一次 entry，
// 后端校验目前只拒绝空值与以 / 开头的路径（frontend-design-plan 4.4、第 8 节第 5 项）。

export type Extension = "ui.page" | "ui.panel" | "ui.action";

export interface UIContribution {
  id: string;
  extension: Extension;
  owner: string;
  provider: string;
  entry: string;
  requires?: string[];
  conflicts?: string[];
  metadata?: Record<string, unknown>;
}

/** entry 只能是插件资源包内的相对路径：拒绝 scheme、绝对路径、反斜杠、.. 与空段。 */
export function validEntry(entry: string): boolean {
  if (!entry || entry.length > 512) return false;
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(entry)) return false;
  if (entry.startsWith("/") || entry.includes("\\") || entry.includes("?") || entry.includes("#")) return false;
  return entry.split("/").every((part) => part !== "" && part !== "." && part !== "..");
}

/** 插件资源在客户端面的同源地址（/plugins/<id>/<entry>）。 */
export function entryURL(contribution: UIContribution): string | undefined {
  if (!/^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$/.test(contribution.provider) || !validEntry(contribution.entry)) return undefined;
  return `/plugins/${contribution.provider}/${contribution.entry}`;
}
