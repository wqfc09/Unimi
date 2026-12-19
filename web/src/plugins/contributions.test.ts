import { describe, expect, it } from "vitest";
import { entryURL, validEntry } from "./contributions";

describe("validEntry", () => {
  it("accepts relative paths inside the plugin bundle", () => {
    expect(validEntry("pages/workbench.js")).toBe(true);
  });
  it.each(["", "/abs.js", "../x.js", "a/../b.js", "a//b.js", "./a.js", "https://evil.test/a.js", "javascript:alert(1)", "a\\b.js", "a.js?x=1"])("rejects %s", (entry) => {
    expect(validEntry(entry)).toBe(false);
  });
});

describe("entryURL", () => {
  it("builds a same-origin plugin URL", () => {
    expect(entryURL({ id: "p", extension: "ui.page", owner: "agent", provider: "agent", entry: "ui/index.js" })).toBe("/plugins/agent/ui/index.js");
  });
  it("rejects unsafe provider ids", () => {
    expect(entryURL({ id: "p", extension: "ui.page", owner: "x", provider: "../x", entry: "a.js" })).toBeUndefined();
  });
});
