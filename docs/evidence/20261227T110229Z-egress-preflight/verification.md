# 出口前置失败分类修复验证

本轮修复范围是出口写入前的失败分类、批次终态与旧提示展示。没有改变身份、版本、暂停、账号启用或出口读回的校验规则。

新增回归先在旧代码上失败，十种前置拒绝均被错误标记为 `egress_change_unconfirmed`。修复后保留具体错误码，确定未发送 PUT 的失败直接结束，重启后仍保留同一原因。发送 PUT 后无法确认结果仍进入后台核对。取消与出口不可用沿用原批次控制，已知未写入的失败不再因取消进入 review。

当前现场形状 `status=error`、`schedulable=false`、出口版本 7 的合成测试通过。三条历史失败发生在第二次读取账号详情之后、出口 PUT 之前，但旧记录没有保存具体拒绝条件。当前身份和版本读回有效，无法据此还原失败时状态。因此发布验收当时尚未确认真实重登结果，也未找到这三条历史失败的具体触发原因。随后经用户授权的真实验证结果见下文。

以下定向检查通过，未运行全仓套件。

```sh
go test ./cmd/server -run 'TestHistorySelectedEgress$|TestReloginBatchEgressPreflightFailure$|TestReloginBatchAutomaticReviewAndResume$' -count=1 -timeout=90s
go test -race ./cmd/server -run 'TestHistorySelectedEgress|TestHistoryEgress|TestReloginBatch' -count=1 -timeout=120s
node --check cmd/server/relogin-batches.js
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
git diff --check
```

Go race 用时 49.688 秒。待提交索引导出到独立临时目录后，同一组定向 Go 测试通过，用时 2.944 秒。浏览器测试使用本地合成账号，验证列表和时间线不再显示旧的继续执行承诺，同时保留暂停、恢复、筛选、焦点、手机布局和后台状态展示。

Linux amd64 应用和浏览器 smoke 均在 Mac 构建。制品保留此前已上线的未提交基线，SOURCE 清单与前版相比仅本轮九个源码/测试文件变化。源码提交仅含本轮修改。


## 发布流程

源码提交 `10f11d9333838e99bd2784576c446096c1e814cd` 已通过 Clash `127.0.0.1:7897` 推送 `origin/main`。上传 13 个文件共 22,842,530 字节，所有 SHA-256 校验通过。

以下发布命令使用 sys1 SSH 别名执行。候选隔离 Sub2，关闭批次和自动恢复，使用实际服务用户分别验收新旧浏览器环境。正式切换在发布锁内暂停 Plus 派发、等在途清零、关闭入口、备份 DB/key，再切换、验收并恢复原派发状态。

```sh
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261227T110229Z-egress-preflight/auth-stage-release.py --release-id 20261227T110229Z-egress-preflight --binary /tmp/20261227T110229Z-egress-preflight/openai-login-web --smoke /tmp/20261227T110229Z-egress-preflight/kkai-auth-login-smoke --verify /tmp/20261227T110229Z-egress-preflight/verify-runtime.sh
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261227T110229Z-egress-preflight/deploy-with-activation.py
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261227T110229Z-egress-preflight/final-check.py
```

发布验收阶段未创建新批次或主动发起真实账号 OAuth。三条历史失败记录保留，旧文案仅在页面展示时纠正，不修改原始审计记录。回滚仅切换版本，须遵循同样的在途检查与备份规则，禁止自动回滚。

## 授权后的真实重登验证

用户随后明确授权 AUTH 3928、3911、3909 各真实重登一次，使用出口 198、分组 13，遇邮箱验证码跳过。提交生成批次 #8，关联原批次 #7。最终 completed，成功 3 项，无失败或邮箱验证跳过。

| AUTH 账号 | 原 Sub2 账号 | 登录回执 | 恢复回执 | 独立读回 |
| --- | --- | --- | --- | --- |
| 3928 | 18100 | 7058 / success | 5188 / completed | active、可调度 |
| 3911 | 18081 | 7059 / success | 5189 / completed | active、可调度 |
| 3909 | 18083 | 7060 / success | 5190 / completed | active、可调度 |

北京时间 2026 年 12 月 27 日 19 时 51 分 29 秒独立读回确认，三个账号均为出口版本 8、出口 198、分组 13，登录实测 IP 为 104.223.77.152。登录和恢复回执无错误码，原远端账号身份保持一致，没有新建远端账号。脱敏证据保存在 [AUTHORIZED_RETRY_ACCEPTANCE.json](AUTHORIZED_RETRY_ACCEPTANCE.json)。

历史出口前置阻断本次未复现，不能据此推断旧失败的具体触发条件。本次补充实际业务验收与文档记录，没有再次修改代码、构建或部署，也没有重复运行已通过的测试。
