# TOTP 失败处理与登录错误展示验证

本次六个源码及测试文件与上一线上 SOURCE 清单不同。其余已上线工作区基线保留。前端提交同时同步该文件此前已部署的请求回执功能。

已通过定向 store race 测试，覆盖 MFA 失败不退役、更新凭据后重新开始、历史失败重开及后台流程重启后停止自动重试。前端合成回执覆盖官方停用、TOTP 失败、本地退役及未知错误，错误码可见，官方停用不显示直接重试。发布脚本定向测试、JavaScript 语法、差异检查、Mac Linux amd64 应用和 smoke 构建通过。未运行完整仓库测试。

验证命令

```sh
go test -race ./internal/store -run '^(TestDiscardedLoginRevokesAccess|TestDiscardedHistory|TestAutomaticPlanRejectionRetiresAcrossRestart|TestAutomaticPlanLegacyTOTPRejectionRemainsRepairable)$' -count=1 -timeout=90s
node --check cmd/server/client.js
node cmd/server/client.test.cjs
python3 scripts/auth-deploy-release_test.py
git diff --check
```

本轮未主动触发真实账号 OAuth。用户自行重登后记录的 account_deactivated 属于官方不可用，保持限制，无法根据日志确认停用原因。
