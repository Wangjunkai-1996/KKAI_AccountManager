# 批量重登前置检查修复 · 发布验收

发布 `20261226T084502Z-batch-preflight` 已完成。2026-12-26 08:48:41 UTC 开始切换，08:58:32 UTC（北京时间 16:58:32）最终验收通过。目标 `sys1` / `ovh-sys1-prod`，入口 https://auth.kkrich.ltd 。

## 结果

- 候选、新旧版浏览器环境、旧版数据库兼容、即时验收、延迟检查及独立盘点全部通过。实际进程运行修复版，`active/running`、`NRestarts=0`。
- 第 36817 代独立核对 427 个远端账号、140 个业务异常，集合与巡检一致；这不是账号全部恢复的证明。
- 有效路由、公开认证边界、4 个 HTTP 代理选项、10 个分组选项及原绑定状态回读通过。
- 原自动派发恢复为 `enabled=true`。数据库备份 `/var/lib/openai-login/backups/accounts-before-20261226T084502Z-batch-preflight.db` 完整性 `ok`，DB/key 权限 `0600`，备份 key 与正式 key 一致；前版及浏览器运行环境保留。
- 运行二进制 SHA-256：`2a0ebb8b0d6b9658fa65fd72a243e9bb2ed13f6d646f077da0085b4572c4cdbb`。

## 用户测试与续验窗口

首次延迟检查期间有用户批量登录在途，严格错误窗口被邮箱验证码业务结果触发而退出。完整原窗口复核保留 28 条 `email_verification_required` 日志，其他登录失败 0 条，服务错误为零；日志条数不等于独立账号数。

用户明确确认已暂停/关闭批次后，核对所有在途计数为零。持同一发布锁核对实际版本、二进制、候选和原设置，不重启、不重复切换、不重放迁移。从 2026-12-26T08:55:11.079648+00:00 开始新的观察窗口，十类错误均为零，完整巡检及独立盘点通过，之后恢复原自动派发。所有初次日志及续验记录保留。

续验命令（通过）：

```sh
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T084502Z-batch-preflight/finish-acceptance.py'
```

[最终验收数据](FINAL_ACCEPTANCE.json) · [业务失败分类](BUSINESS_LOGIN_REVIEW.json) · [候选验收](CANDIDATE_ACCEPTANCE.json)。原始日志、源码指纹、源码补丁及执行工具保存在对应服务器 release 目录。

## 修正内容

生产截图中的“未尝试即跳过”有两个独立原因：批次在刷新前按过期远端快照排除了已绑定账号；选择原账号分组后，HTTP 入口又误用了创建新账号的校验。此前浏览器模拟与 worker 串联未覆盖该 HTTP 校验，因此漏检。

现在批次先冻结本地绑定与凭据版本，每个账号执行前重新读取原 Sub2 状态，核对后实际重登；历史邮箱验证码记录不会直接触发跳过。原账号交付使用更新参数校验，只有本次登录返回邮箱验证码要求才计入“跳过”。无原绑定、处理中的任务或无法核实的绑定单独显示“未执行”及原因。继续保留原账号 ID、手动 IP/分组选择、失败不改组和恢复可用性核对。

新增 HTTP 入口测试使用模拟 OAuth/代理，经过实际请求解析、校验、SSE、存储及交付排队；证明已有邮箱验证记录和所选分组都不会阻止本次登录，并且持久化交付仍为 `allow_create=false`、固定原远端 ID。

发布工具补入网关 socket 停止/恢复，避免停服备份期间请求提前拉起旧版；发生迁移或启动失败时不会通过网关自动拉起诊断中的服务。

## 源码与回退

功能修复 `e529068` 与保持既有工作区基线独立的 `5a6ccd9` 均已推送 `origin/main`。发布基于 `5a6ccd9` 加此前已上线的工作区基线构建，完整文件指纹、源码补丁与执行工具保存在本次 release 目录。没有新增数据库迁移，历史 workspace 回执核对为 `already_applied`。

前版 `20261226T062617Z-batch-skip-group` 保留为回滚版本。回退只切版本，不覆盖业务数据库，不自动撤销远端 IP 或分组变更；禁止自动回滚。真实账号完整 OAuth 及原 Sub2 恢复仍由用户验证。

## 发布命令

```sh
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T084502Z-batch-preflight/auth-stage-release.py --release-id 20261226T084502Z-batch-preflight --binary /tmp/20261226T084502Z-batch-preflight/openai-login-web --smoke /tmp/20261226T084502Z-batch-preflight/kkai-auth-login-smoke --verify /tmp/20261226T084502Z-batch-preflight/verify-runtime.sh'
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T084502Z-batch-preflight/deploy-with-activation.py'
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T084502Z-batch-preflight/final-check.py'
```

## 本地验证（通过）

```sh
node --check cmd/server/client.js
node cmd/server/client.test.cjs
go test ./cmd/server -run '^Test(HistoryBatchHTTPGroupReachesLogin|LoginDeliveryValidationSeparatesOriginalFromCreate|HistoryLoginReauthorizationUsesOriginalBinding|HistorySelectedEgressManualCodeDelivery|HistoryEgressRequestRequiresBinding)$' -count=1 -timeout 45s
go test -race ./cmd/server -run '^Test(HistoryBatchHTTPGroupReachesLogin|LoginDeliveryValidationSeparatesOriginalFromCreate|HistorySelectedEgressManualCodeDelivery|HistoryEgressRequestRequiresBinding)$' -count=1 -timeout 60s
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
python3 scripts/auth-deploy-release_test.py
git diff --cached --check
./build-linux.sh /tmp/20261226T084502Z-batch-preflight/openai-login-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/20261226T084502Z-batch-preflight/kkai-auth-login-smoke
```

在精确待提交源码快照中，另通过：

```sh
go test ./cmd/server -run '^Test(HistoryBatchHTTPGroupReachesLogin|LoginDeliveryValidationSeparatesOriginalFromCreate|HistoryLoginReauthorizationUsesOriginalBinding)$' -count=1 -timeout 45s
python3 scripts/auth-deploy-release_test.py
```

没有运行全量测试套件。HTTP 测试仅模拟外部登录/代理边界，实际经过请求解析、分组校验、SSE、存储与原账号交付排队；浏览器测试对过期远端缓存，以及成功、邮箱验证码、其他失败、连接中断四种结果验证逐账号继续。原有手填验证码与原账号更新/分组回读的 worker 串联检查保留并通过。

本轮未替用户触发真实 OAuth，真实账号端到端恢复仍由用户验收。发布工具另补网关 socket 防提前拉起旧版的保护，忙碌保护、启动失败、迁移失败与入口恢复定向测试通过。
