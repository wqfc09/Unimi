import { pathToFileURL } from "node:url";

const [modulePath, payload] = process.argv.slice(2);
const task = JSON.parse(Buffer.from(payload, "base64").toString("utf8"));
const result = { completed: 0, truncated: false };
let browser;
let stage = "launch";
try {
  const { chromium } = await import(pathToFileURL(modulePath).href);
  browser = await chromium.launch({ channel: "chrome", headless: true, timeout: 12000 });
  const context = await browser.newContext({ acceptDownloads: false });
  const page = await context.newPage();
  page.setDefaultTimeout(5000);
  stage = "navigate";
  const response = await page.goto(task.url, { waitUntil: "domcontentloaded", timeout: 15000 });
  if (!response?.ok()) throw new Error("页面加载失败");
  for (const step of task.steps ?? []) {
    stage = step.action;
    const target = page.locator(step.selector);
    switch (step.action) {
      case "click": await target.click(); break;
      case "fill": await target.fill(step.value); break;
      case "press": await target.press(step.value); break;
      case "wait": await target.waitFor({ state: "visible" }); break;
      default: throw new Error("不支持的浏览器操作");
    }
    result.completed++;
  }
  stage = "extract";
  const target = page.locator(task.selector);
  if (task.extract === "count") {
    result.count = await target.count();
  } else if (task.extract === "text") {
    const text = await target.innerText();
    result.text = text.slice(0, 4096).toWellFormed();
    result.truncated = text.length > 4096;
  } else {
    throw new Error("缺少结果类型");
  }
  await context.close();
} catch {
  // 错误正文可能含网址、输入值或网页内容，只返回出错步骤和已完成的数量。
  result.stage = stage;
  process.exitCode = 1;
} finally {
  await browser?.close();
}
process.stdout.write(JSON.stringify(result));
