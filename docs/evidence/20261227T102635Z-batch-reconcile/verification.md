# 批次自动核对发布验证

本轮采用定向验证，未运行全仓测试，未主动提交真实账号 OAuth。

## 本地验证

修复阶段以下检查全部通过。Go race 用时分别为 20.374 秒和 9.299 秒。

```sh
go test -race ./cmd/server ./internal/store -run '^TestReloginBatch' -count=1 -timeout=90s
node cmd/server/client.test.cjs
node --check cmd/server/relogin-batches.js
python3 scripts/auth-stage-release_test.py
python3 scripts/auth-deploy-release_test.py
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
git diff --check
```

发布时将待提交索引导出到独立临时目录，执行以下定向检查通过，server 0.926 秒、store 0.404 秒。确认本次提交无需依赖其他未提交源码才能编译和完成批次测试。

```sh
go test ./cmd/server ./internal/store -run '^TestReloginBatch' -count=1 -timeout=90s
```

发布脚本补齐候选验收对 waiting 状态的检查后，重新运行 `python3 scripts/auth-stage-release_test.py`，全部通过。Mac 构建完成。

```sh
./build-linux.sh /tmp/20261227T102635Z-batch-reconcile/openai-login-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/20261227T102635Z-batch-reconcile/kkai-auth-login-smoke
```

`RELEASE` 在上述命令中对应本记录目录名称。制品保留先前已上线的工作区源码基线。与前版 SOURCE 清单比较，既有源码文件仅有本次批次相关文件变化，新增自动核对实现及测试。实际文件指纹、二进制指纹和未提交基线补丁保存在正式 release 的 SOURCE.json 与 source.patch，权限 0600。

覆盖 111 个合成账号和 4 条旧 review、8 个并发请求、等待去重、请求幂等、暂停/取消/重启、核对退避、回执目标隔离、原任务成功不重复登录、按钮旁错误持续显示及手机布局。

## 发布执行

源码通过 Clash HTTP 代理 `127.0.0.1:7897` 推送 `origin/main`。最初代理链路 TLS 握手失败，后续重试成功，没有直连回退或修改代理配置。

上传使用 `scripts/sys1-upload.py`，所有文件 SHA-256 校验通过。远端先解压并按 SOURCE 校验二进制和 smoke，明确设置可执行权限，再执行以下命令。

```sh
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261227T102635Z-batch-reconcile/auth-stage-release.py --release-id 20261227T102635Z-batch-reconcile --binary /tmp/20261227T102635Z-batch-reconcile/openai-login-web --smoke /tmp/20261227T102635Z-batch-reconcile/kkai-auth-login-smoke --verify /tmp/20261227T102635Z-batch-reconcile/verify-runtime.sh
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261227T102635Z-batch-reconcile/deploy-with-activation.py
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261227T102635Z-batch-reconcile/final-check.py
```

发布封装持有项目发布锁，保存原自动派发设置，暂停后等待在途清零。切换前停 gateway socket/service，生成 SQLite 一致性备份与 key 备份，原子切换并恢复入口。候选、正式及回滚运行环境均使用实际服务身份验证。即时验收后等待 60 秒，核对完整巡检代次和独立账号集合，全部通过后恢复原派发设置。

新状态 waiting 不会被旧版执行。回退前应先处理或取消等待意图，重新检查在途和备份。禁止自动回滚，不覆盖生产数据库。
