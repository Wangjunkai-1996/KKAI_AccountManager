# 批量重登前置检查修复 · 延迟验收待续

修复版 `20261226T084502Z-batch-preflight` 已于 2026-12-26 08:48:41 UTC 开始切换，实际进程已确认运行此版本。候选、浏览器运行环境、旧版数据库兼容和即时验收通过。

**尚不能标记发布完成**：延迟检查期间有用户批量登录在途，错误窗口记录 `email_verification_required`。截至本次只读日志核对，18 条登录失败日志均属于此类，其他服务错误为零；发布脚本严格的 `login_failed=0` 门禁阻止继续。没有自动回滚，原 Plus 自动派发暂时保持暂停。已请求用户暂停批次，收到确认后持发布锁复核空闲、保留原窗口分类证据，以新观察窗口续做延迟检查和独立盘点，通过后恢复原设置。

续验脚本已准备并上传但尚未执行：`/tmp/20261226T084502Z-batch-preflight/finish-acceptance.py`。需先核对用户暂停确认、实际版本/进程、在途计数与原开关记录；不得重复切换或重放迁移。原始初次发布日志保存于同目录 `deploy.log`（本地），正式 release 已有 `ACCEPTANCE.json` 和 `ACTIVATION_BEFORE.json`。完整最终验收数据尚未生成。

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
