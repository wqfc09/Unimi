import { createBrowserRouter } from "react-router";
import { Shell } from "./Shell";
import { OverviewPage } from "../pages/Overview";
import { SystemPage } from "../pages/System";
import { PlannedPage } from "../pages/Planned";
import { ConsolePage } from "../pages/Console";
import { WorkDetailPage } from "../pages/WorkDetail";
import { InboxPage } from "../pages/Inbox";
import { StoragePage } from "../pages/Storage";
import { WorkbenchPage } from "../pages/Workbench";

export const router = createBrowserRouter([
  {
    path: "/",
    element: <Shell />,
    children: [
      { index: true, element: <OverviewPage /> },
      { path: "console", element: <ConsolePage /> },
      { path: "work", element: <WorkDetailPage /> },
      { path: "todo", element: <InboxPage /> },
      { path: "workbench", element: <WorkbenchPage /> },
      { path: "storage", element: <StoragePage /> },
      { path: "resident", element: <PlannedPage title="常驻" what="常驻 Agent 尚未启用。" /> },
      { path: "system", element: <SystemPage /> },
      { path: "*", element: <PlannedPage title="没有这个页面" what="地址可能拼错了，或这个页面属于尚未加载的插件。" /> },
    ],
  },
]);
