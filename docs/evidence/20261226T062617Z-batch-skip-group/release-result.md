# 邮箱验证码跳过与 Sub2 分组发布验收

发布 `20261226T062617Z-batch-skip-group` 已完成，2026-12-26 06:38:09 UTC（北京时间 14:38:09）最终验收通过。目标 `sys1` / `ovh-sys1-prod`，SSH 用户 `tokk`，服务用户 `openai-login`。入口 https://auth.kkrich.ltd 。

## 结果

- 候选、新旧版浏览器环境、旧版数据库兼容、即时及延迟验收通过，服务 `active/running`、`NRestarts=0`，十类发布窗口服务错误均为零。
- 原 Plus 自动派发已恢复为 `enabled=true`。有效 Nginx → Unix socket → 18082 路由、公开认证边界通过。
- 第 36677 代独立核对 425 个远端账号、124 个业务异常，集合与该代巡检一致；不将这些账号视为已恢复。
- 只读确认 4 个可选 HTTP 代理、10 个 Sub2 分组，原绑定回读包含出口版本、分组和凭据版本。
- 运行二进制 SHA-256：`bc03841b7749ea55afea44700ada9a96d9458a438db91adcb65bfe4ca26ec438`。
- 回滚版本 `20261226T055446Z-batch-relogin` 的二进制、Node、driver 和运行环境材料保留。备份 `/var/lib/openai-login/backups/accounts-before-20261226T062617Z-batch-skip-group-resume.db` 完整性 `ok`，DB/key 权限均 `0600`，备份 key 与正式 key 一致。

详见 [最终验收数据](FINAL_ACCEPTANCE.json) 和 [候选验收数据](CANDIDATE_ACCEPTANCE.json)。原始中断日志、续验日志、源码补丁及工具保存在服务器对应 release 目录。禁止自动回滚；回退只切版本，不覆盖业务数据库，也不会撤销已确认的远端 IP 或分组变更。


## 本次行为

- “需处理 → 批量重试登录”遇到邮箱验证码直接跳过，不自动取码、不等待手填，继续后续账号；普通 AUTH 批量登录和单账号登录仍支持原验证码流程。
- 同一确认框可以手动选择登录/长期绑定 IP，以及 Sub2 分组。默认保留各账号现有配置。
- 分组只在登录成功且新凭据探测通过后写入原 Sub2 账号并回读核对；跳过或登录失败不改分组。分组不可用、写入不确定或回读不一致均不计恢复成功。
- 原 Sub2 ID 不变，不新建账号。IP 先绑定再登录，登录失败仍保留所选 IP；分组更新与之不同，确认框分别说明。
- 用户已关闭或刷新旧批量页面；生产核对旧批次停止、在途登录为零后才准备发布。

## 来源和边界

功能源码提交 `4e457cf5b2901943acd6151c8ac322d257c3d4e2` 已推送 `origin/main`。本地发布构建保留已上线但尚未提交的 Direct、巡检进度和普通登录回执基线；没有把这些无关工作混入功能提交。精确源码补丁、文件指纹及发布工具保存在服务器正式 release 目录。

未新增数据库迁移，历史 workspace 迁移回执核对为 `already_applied`。完整测试套件未运行；真实账号登录由用户验收。

## 发布中断与续验

初次切换时，仍启用的网关 socket 收到请求，通过 `Requires=openai-login.service` 在版本链接切换前重新启动了旧二进制。发布脚本的实际二进制检查拦住了错误结果；未宣称成功，未自动回滚。

持同一发布锁核对候选、版本链接、二进制哈希、回滚材料和原自动派发意图后，短暂停止网关 socket/service，确认在途归零、停止服务并另建一致性备份，再启动已验证的目标二进制并恢复网关。没有重复切换版本、重放迁移或覆盖业务数据库。续验仍执行服务身份浏览器检查、即时健康/静态资源/认证边界、60 秒延迟、完整巡检及独立盘点，通过后才恢复原自动派发。

后续发布停服前应先停止 `openai-login-gateway.socket` 和 `openai-login-gateway.service`；确认目标二进制已启动并健康后恢复 socket，避免请求提前启动旧版。此操作需在同一发布锁内，失败路径恢复入口且不自动回滚。

## 发布命令

```sh
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T062617Z-batch-skip-group/auth-stage-release.py --release-id 20261226T062617Z-batch-skip-group --binary /tmp/20261226T062617Z-batch-skip-group/openai-login-web --smoke /tmp/20261226T062617Z-batch-skip-group/kkai-auth-login-smoke --verify /tmp/20261226T062617Z-batch-skip-group/verify-runtime.sh'
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T062617Z-batch-skip-group/deploy-with-activation.py'
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T062617Z-batch-skip-group/resume-acceptance.py'
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T062617Z-batch-skip-group/final-check.py'
```

初次正式发布命令在实际二进制核对处退出 1；候选、同版本续验及最终只读检查结果见本页结果部分。远端 `release-tools/` 保留执行脚本。

## 本地验证命令（全部通过）

```sh
node --check cmd/server/client.js
node cmd/server/client.test.cjs
go test ./cmd/server ./internal/login ./internal/store -run '^Test(HistorySelectedEgress|HistoryEgressRequestRequiresBinding|WithoutEmailVerification|ManualEmailCode|DeliveryOptionsPreserveGroups|AccountDeliveryExistingBinding|HistoryDeliveryRejectsStaleBinding|DeliveryOptionsDefaultsSnapshotAndGroups)' -count=1 -timeout 60s
go test ./cmd/server ./internal/store -run '^Test(BoundDeliveryGroup|HistorySelectedEgressManualCodeDelivery|DeliveryOptionsValidateForImport)' -count=1 -timeout 45s
go test -race ./cmd/server ./internal/login ./internal/store -run '^Test(BoundDeliveryGroup|HistorySelectedEgressManualCodeDelivery|WithoutEmailVerification|DeliveryOptionsValidateForImport)' -count=1 -timeout 60s
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
git diff --cached --check
./build-linux.sh /tmp/20261226T062617Z-batch-skip-group/openai-login-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/20261226T062617Z-batch-skip-group/kkai-auth-login-smoke
```

另在精确待提交源码的临时快照中通过以下检查，确保本次提交不依赖未提交的既有功能：

```sh
go test ./cmd/server ./internal/login ./internal/store -run '^Test(HistorySelectedEgress|HistoryEgressRequestRequiresBinding|WithoutEmailVerification|BoundDeliveryGroup|DeliveryOptionsValidateForImport|DeliveryOptionsPreserveGroups)' -count=1 -timeout 60s
node cmd/server/client.test.cjs
```

完整测试套件未运行。浏览器测试屏蔽外部网络，以本地 HTTP/SSE 模拟验证码、登录和 Sub2。真实账号 OAuth 与完整业务恢复由用户验收；本次发布验证不触发真实登录或远端账号写入。原发布脚本与上一版本逐文件相同，复用其已通过的定向检查。
