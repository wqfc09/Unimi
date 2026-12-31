---
name: unimi-run
description: 开始受管任务时确认当前副本、可用工具和任务边界。
---

用 Bash 的 pwd 确认当前工作目录。用 Pi 原生 read、edit、write 和 Bash 处理当前副本。脚本和相对路径以这个目录为准。遇到访问拒绝时停止相关操作，说明需要的资源。

需要协作时先查当前 Unimi MCP 目录，按已开放工具的参数调用。凭据、宿主配置和其他任务的目录不属于交付内容。结束前按需读取 unimi-checkpoint。
