# 独立批量处理页上线验收

- release：`20261226T105452Z-durable-batches`；北京时间 2026-12-26 19:05:17 完成最终验收。
- 功能源码 `05475d1`，发布门禁 `b72e2fe`，均已推送 `origin/main`。制品基于工作区真实源文件，保留此前已经部署的未提交改动；完整 SOURCE.json/source.patch 位于服务器 release 私有记录中。
- 二进制 SHA-256：`899e9de492e318c16f41418576eb37fe9d1f7dec1d547d767338b842c9055bdb`。
- 入口：[批量处理](https://auth.kkrich.ltd/#panel-batches)。可选账号、IP、分组；后台执行并保存逐项进度，关页不中断；支持暂停/继续/取消和失败项新批重试。
- 只在本次登录遇到邮箱验证码时跳过；历史验证码状态不提前排除。普通单账号手动验证码仍保留。原 Sub2 账号更新并可调度、IP/分组回读符合才计为成功，不新建替代账号。

## 发布结果

候选隔离、candidate worker 禁用、服务用户新/旧版浏览器 smoke、新 schema 旧版兼容、认证边界、生产运行环境、即时和延迟验收均通过。正式 worker_running=true，新增 JS 与本地 SHA 匹配，IP 与分组目录可用。服务 active/running、NRestarts=0，实际 PID 1859216。

独立盘点第 36940 代共 423 个账号，121 个业务异常的 ID 集合与服务巡检结果一致；这些是待恢复的账号状态，不是发布故障。11:00:39–11:05:17 UTC 窗口十类服务/OAuth 错误聚合均为 0。自动派发原设置 enabled=true 已恢复。

实际 AUTH 服务用户 Chrome 使用 `racknerd-104-ipv4` / route 198 / proxy 88，观测公网 IP `104.223.77.152`，与 Sub2 出口目录一致；代理检测 HTTP 200。此检查未提交真实 OAuth 或改写账号。[网络核对结果](NETWORK.json)

有效 Nginx auth 域名路由 → `/run/tls/auth/login.sock` → gateway `127.0.0.1:18082` 已检查。正式 SQLite 一致性备份 `/var/lib/openai-login/backups/accounts-before-20261226T105452Z-durable-batches.db` 与对应 accounts.key 均 0600，数据库 integrity_check=ok，密钥与原件一致。

保留回滚版 `/opt/openai-login/releases/20261226T090708Z-bound-direct`，二进制、Node、driver 和 smoke 已核验；未执行回滚。实际来源清单、源码差异和发布工具保存在正式 release 下。

## 验证边界

本地定向 Go/race、vet、前端单元、桌面/手机浏览器、关页重开、发布脚本检查均通过。完整测试套件未运行。[精确命令、结果及覆盖说明](verification.md)

本次没有用真实账号执行 OAuth；原 Sub2 成功恢复、分组/IP 写回通过模拟网络集成验证，线上真实账号仍由批次逐项核验，不能将发布验收等同于真实账号已恢复。

[最终验收](FINAL_ACCEPTANCE.json) · [候选验收](CANDIDATE_ACCEPTANCE.json)
