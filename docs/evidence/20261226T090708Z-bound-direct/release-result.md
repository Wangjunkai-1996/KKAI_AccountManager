# 原绑定直连重登修复 · 发布验收

发布 `20261226T090708Z-bound-direct` 已完成。2026-12-26 09:10:24 UTC 开始切换，09:14:41 UTC（北京时间 17:14:41）最终验收通过。目标 `sys1` / `ovh-sys1-prod`，入口 https://auth.kkrich.ltd 。

候选、新旧版浏览器环境、数据库回退兼容、即时和延迟检查均通过。实际进程运行修复版，active/running、NRestarts=0；发布窗口十类错误均为零，有效网关与公开认证边界通过。第 36833 代独立盘点 427 个账号、141 个业务异常，与巡检集合一致；这些业务异常不代表发布服务故障。

正式版 `/api/proxy-check` 显式 direct 实测公网 IP 为 `51.81.109.154`，与账号 4932 原 Sub2 18678 的 primary route 9 相同，reachable=true。验证过程没有提交账号登录或写远端账号，原绑定保留。原 Plus 自动派发恢复为 enabled=true。

一致性备份 `/var/lib/openai-login/backups/accounts-before-20261226T090708Z-bound-direct.db` 完整性 ok，数据库与备份 key 权限 0600、key 与正式文件一致。二进制 SHA-256：`44b6e38aeec9260e6f0021b8fedc7822d30045213e5c507b6052bac77e51fd08`。

[最终验收数据](FINAL_ACCEPTANCE.json) · [候选验收](CANDIDATE_ACCEPTANCE.json)。原始日志、制品、SOURCE.json、source.patch 及执行工具保存在服务器同名 release 目录。

## 根因与修复

AUTH 4932 / 原 Sub2 18678 的主出口是 route 9（direct），Sub2 记录公网 IPv4 为 51.81.109.154。原重登公共入口 `boundAccountLoginProxy` 只接受 proxy，首次登录和交付可选择 direct，但已有绑定的单个重登、批量重登、自动恢复都会把 direct 拒绝为 egress_unavailable。

本次在公共绑定出口逻辑支持 direct，复用已有显式直连解析，并要求出口有效、实际直连公网 IPv4 与 Sub2 主出口 IP 一致。IP 不明、不一致、连接失败仍拒绝，无备用出口切换，不改原账号绑定。公网地址观察使用固定 HTTPS api.ipify.org、显式 IPv4 直连，5 秒超时、响应限长和禁止跳转，不发送账号或令牌。观察服务不可用时无法证明相同出口，重登继续安全停止。

HTTP 回归测试经过真实请求解析、绑定核对与 SSE，模拟外部 OAuth；证明 route 9 一致时到达登录函数。原 HTTP 代理行为及 IP 不一致等保护定向测试通过。

本次未修改数据库 schema、前端批量重试、手动 IP/分组或验证码处理语义。构建基于提交 298e345 加既有已上线工作区基线；与上一版逐文件比对只有六个本次文件变化。完整源码文件指纹及源码补丁随制品保留。源码已推送 origin/main。

## 发布命令

```sh
python3 scripts/sys1-upload.py --remote-dir /tmp/20261226T090708Z-bound-direct /tmp/20261226T090708Z-bound-direct/*.gz /tmp/20261226T090708Z-bound-direct/*.py /tmp/20261226T090708Z-bound-direct/SOURCE.json /tmp/20261226T090708Z-bound-direct/source.patch /tmp/20261226T090708Z-bound-direct/verify-runtime.sh
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T090708Z-bound-direct/auth-stage-release.py --release-id 20261226T090708Z-bound-direct --binary /tmp/20261226T090708Z-bound-direct/openai-login-web --smoke /tmp/20261226T090708Z-bound-direct/kkai-auth-login-smoke --verify /tmp/20261226T090708Z-bound-direct/verify-runtime.sh'
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T090708Z-bound-direct/deploy-with-activation.py'
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T090708Z-bound-direct/final-check.py'
```

## 回退与验收边界

保留前版 20261226T084502Z-batch-preflight 及浏览器环境。回退只切二进制，不覆盖业务数据库，不撤销远端账号绑定；禁止自动回滚。此次未触发真实账号 OAuth，没有证明该账号已重新取得有效凭据或恢复调度。截图中的 Token revoked 仍需用户在修复版重登后更新原账号并核验可用。

## 本地定向验证

以下均通过，完整测试套件未运行。

```sh
go test ./cmd/server ./internal/login -run '^Test(BoundAccount|RecoveryLoginUsesCurrentSub2Egress|DirectPublicIPv4|ProxyCheck|HistoryBatchHTTPGroupReachesLogin)' -count=1 -timeout 60s
go test -race ./cmd/server ./internal/login -run '^Test(BoundAccount|RecoveryLoginUsesCurrentSub2Egress|HistoryBoundDirectHTTPReachesLogin|DirectPublicIPv4|CheckProxyURL)' -count=1 -timeout 60s
go test ./internal/login -run '^Test(DirectPublicIPv4|CheckProxyURL)' -count=1 -timeout 60s
git diff --check
./build-linux.sh /tmp/20261226T090708Z-bound-direct/openai-login-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/20261226T090708Z-bound-direct/kkai-auth-login-smoke
```

Race 定向测试：server 17.048s、login 1.055s；计时字段调整后最近范围复测 login 0.039s。

覆盖：原绑定 direct 与实际公网 IPv4 一致时进入真实 HTTP/SSE 登录入口（OAuth 模拟）；IP 不同、未知、IPv6、私网、代理模式替换及不可达拒绝；HTTP 代理原行为保持；IP 观察请求有超时、限长、禁止跳转、忽略环境代理及取消处理。所有测试使用本地模拟服务，不提交真实账号。

新版本与上一版 SOURCE.json 逐文件比对仅六个本次文件变化；既有未提交工作区基线原样保留。真实账号 OAuth 成功与原 Sub2 恢复可用仍需用户验收。
