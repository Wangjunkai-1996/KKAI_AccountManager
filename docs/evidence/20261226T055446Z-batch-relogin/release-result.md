# 批量重试登录发布验收

发布 `20261226T055446Z-batch-relogin` 已完成。2026-12-26 05:58:18 UTC 开始切换，06:02:58 UTC 最终验收通过（北京时间 14:02:58）。目标为 `sys1`，主机 `ovh-sys1-prod`，SSH 用户 `tokk`，服务用户 `openai-login`。入口为 https://auth.kkrich.ltd 。

## 结果

- 候选、新旧版浏览器运行环境、旧版数据库读取兼容、即时验收、延迟验收全部通过。
- 当前实际二进制 SHA-256：`f347af85e7e23b631969c15a13e748da57bbba6a062344a3be47987822a9a0ae`；静态资源与候选一致。
- 服务 `active/running`，`NRestarts=0`；发布窗口十类服务错误全部为 0。
- 第 36645 代独立核对 425 个远端账号、125 个远端业务异常，账号及异常集合与该代巡检一致。发布前读到 124 个业务异常，数量在运行中变化；不将这些账号视为已恢复，也不宣称异常集合与发布前完全相同。
- 生效的 Nginx AUTH 路由为 `/run/tls/auth/login.sock`，socket-proxyd 指向 `127.0.0.1:18082`；公网原生登录页及未认证 API 边界通过。
- 只读业务检查确认出口目录可用、4 个可选 HTTP 代理；原绑定接口返回出口版本、绑定存在性及本地凭据版本。没有为发布验收触发真实登录或远端账号写入。
- 发布期间暂停原 Plus 自动派发，等待在途归零；全部门禁通过后恢复原 `enabled=true`。
- 数据库一致性备份完整性为 `ok`；DB/key 备份均为 `0600`，备份密钥与正式密钥一致。

详见 [最终验收数据](FINAL_ACCEPTANCE.json) 与 [候选验收数据](CANDIDATE_ACCEPTANCE.json)。即时/延迟原始证据、运行环境日志、源码指纹、源码补丁和发布工具保存在 `/opt/openai-login/releases/20261226T055446Z-batch-relogin/`。

## 来源和回退

从本地 `cee886ffd694b92302bc8dcb9859db5bdb03bb4c` 加已验证工作区构建，保留此前已部署的 Direct、巡检进度和普通登录回执功能。未提交或推送代码。`SOURCE.json` 记录构建来源和文件哈希，`source.patch` 包含本次运行源码及既有工作区基线。

本次未新增数据库迁移；发布工具核对历史 workspace 迁移回执，状态为 `already_applied`，没有再次迁移。

回退版本为 `20261224T085923Z-login-receipts`，二进制、Node、driver 和浏览器 smoke 材料已验证并保留。一致性备份为 `/var/lib/openai-login/backups/accounts-before-20261226T055446Z-batch-relogin.db`。禁止自动回滚；需要回退时先核对在途登录和交付，只切版本，不覆盖业务数据库。用户已经确认的新 IP 绑定属于远端业务状态，切回旧二进制不会撤销它。

## 本次执行的验证与发布命令

以下本地检查均通过。继续采用此前通过的批量流程定向测试，未重复运行未变化的测试，未运行全仓库完整套件。

```sh
python3 scripts/auth-deploy-release_test.py
python3 scripts/auth-stage-release_test.py
python3 scripts/auth_inspection_gate_test.py
bash -n verify-runtime.sh
./build-linux.sh /tmp/20261226T055446Z-batch-relogin/openai-login-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/20261226T055446Z-batch-relogin/kkai-auth-login-smoke
```

上传使用 `scripts/sys1-upload.py --remote-dir /tmp/20261226T055446Z-batch-relogin`，包含 gzip 压缩的两份二进制、标准发布脚本、依赖模块、运行环境验证脚本及来源记录。11 个文件共 22,849,823 字节，14.625 秒完成，全部 SHA-256 一致；解压后再次核对应用二进制哈希。

隔离候选命令（通过）：

```sh
ssh -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T055446Z-batch-relogin/auth-stage-release.py --release-id 20261226T055446Z-batch-relogin --binary /tmp/20261226T055446Z-batch-relogin/openai-login-web --smoke /tmp/20261226T055446Z-batch-relogin/kkai-auth-login-smoke --verify /tmp/20261226T055446Z-batch-relogin/verify-runtime.sh'
```

正式发布命令（通过）：

```sh
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T055446Z-batch-relogin/deploy-with-activation.py'
```

该包装器在同一发布锁内保存原自动派发状态、暂停并等待队列空闲，调用已有 `auth-deploy-release.py` 的完整 `deploy` 门禁。参数为 `delay_seconds=60`、`auth_mode=session`、`skip_independent_inspection=false`；通过后恢复原派发状态。包装器及依赖已归档在正式版本的 `release-tools/` 中。

## 真实账号待验收

用户刷新页面后，在“需处理”勾选账号 → “批量重试登录” → 保留原出口或手动选择 IP → 开始。需要验证码时填写当前账号验证码，后续登录和原 Sub2 更新自动继续。以“原 Sub2 恢复成功”为通过标准。

此项由用户实际测试；候选和生产健康验收不能替代真实 OAuth、验证码及原 Sub2 凭据恢复的端到端业务验收。执行期间保持页面打开。新 IP 先绑定，登录失败也保留；只在受支持的 HTTP 代理出口中选择，VM2 托管出口不由该选择器修改。
