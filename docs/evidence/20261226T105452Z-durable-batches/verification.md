# 独立批量处理页验证记录

范围：持久化后台批次、原账号重登、选 IP / 分组、本次邮箱验证码跳过、原 Sub2 恢复核验、发布隔离。完整测试套件未运行。

## 定向命令与结果

```sh
go test -race ./cmd/server ./internal/store ./internal/login -run 'TestReloginBatch|TestAdminLoginAndSessionBoundary|TestHistoryBatchHTTP|TestHistoryBoundDirectHTTP|TestLoginDeliveryValidation|TestHistorySelectedEgress|TestHistoryEgressRequest|TestBoundDeliveryGroup|TestDirectPublicIPv4|TestObservePublicIPv4|TestWithoutEmailVerification' -count=1 -timeout=90s
# PASS: server 35.877s / store 3.160s / login 1.067s
go test ./internal/login -run 'TestDirectPublicIPv4|TestObservePublicIPv4' -count=1 -timeout=30s
# PASS，覆盖最终 direct sentinel 归一化修正
go test ./cmd/server ./internal/store -run 'TestHistorySelectedEgress|TestBoundDeliveryGroup|TestBeginAttempt|TestAccountDeliveryExistingBinding|TestHistoryLogin' -count=1 -timeout=90s
# PASS（store 无匹配测试）
go vet ./cmd/server ./internal/store ./internal/login
# PASS
node cmd/server/client.test.cjs
# PASS
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
# PASS
python3 scripts/auth-stage-release_test.py
# PASS
python3 scripts/auth-deploy-release_test.py
# PASS
git diff --check
git diff --cached --check
# PASS
./build-linux.sh /tmp/20261226T105452Z-durable-batches/openai-login-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/20261226T105452Z-durable-batches/kkai-auth-login-smoke
# PASS: Mac 交叉编译 Linux amd64
```

独立暂存源码 /tmp/auth-batch-staged-source 也运行了定向测试和 client.test.cjs。首次定向测试发现 direct 出口解析依赖仍在未提交基线中；补充最小依赖提交后，以下最近相关范围通过：

```sh
go test ./cmd/server ./internal/login -run 'TestHistoryBoundDirectHTTP|TestResolveDirectEgress|TestResolveEgressRoutes|TestObservePublicIPv4' -count=1 -timeout=60s
# PASS
```

## 覆盖与限制

- 真正的后台 worker 在 HTTP 请求上下文取消后仍执行；存储重开后继续读取批次；断点核对已保存 attempt / delivery，不重复 OAuth。
- 模拟 OAuth / Sub2 网络的端到端集成调用真实 store、登录编排及原账号交付引擎，验证原账号 901 只更新不新建、分组 7、IP 一致和最终调度核验。
- 前端浏览器测试关闭页面后由独立 mock 服务计时推进三个任务，重新打开恢复状态；配合后台 worker 测试验证两侧契约，不将前端 fixture 当真实 OAuth。
- 验证历史验证码状态仍重试，本次实际验证码跳过；普通手填验证码入口保留；暂停、继续、取消、复核、重复提交、账号锁、凭据版本冲突均有定向覆盖。
- 桌面 / 手机截图检查通过。Impeccable detect 指出了原全局样式已有的问题；未扩展本次范围重做全站。
- 本次发布不提交真实账号 OAuth，不将健康检查或模拟成功等同于真实账号已经恢复。线上真实账号最终成功仍以该批次逐项的原 Sub2 恢复核验为准。
- 制品包含工作区已有且先前部署的修改，SOURCE.json 和私有 source.patch 留存实际源码身份；提交只包含本任务及其最小必要依赖，未提交无关用户改动。

## 生产发布命令

```sh
python3 scripts/sys1-upload.py --remote-dir /tmp/20261226T105452Z-durable-batches /tmp/20261226T105452Z-durable-batches/*.gz /tmp/20261226T105452Z-durable-batches/*.py /tmp/20261226T105452Z-durable-batches/SOURCE.json /tmp/20261226T105452Z-durable-batches/source.patch /tmp/20261226T105452Z-durable-batches/verify-runtime.sh
# 上传 SHA 校验通过。上传器生成的 verify-runtime.sh 起初无执行权限；暂存预检拒绝，补 chmod 755 后继续，未提前切换。
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T105452Z-durable-batches/auth-stage-release.py --release-id 20261226T105452Z-durable-batches --binary /tmp/20261226T105452Z-durable-batches/openai-login-web --smoke /tmp/20261226T105452Z-durable-batches/kkai-auth-login-smoke --verify /tmp/20261226T105452Z-durable-batches/verify-runtime.sh
# sys1：候选/回滚服务用户浏览器 smoke、隔离数据库、旧版兼容、批量 worker 禁用、静态资源、认证边界均通过。
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T105452Z-durable-batches/deploy-with-activation.py
# sys1：持锁暂停自动派发、等待空闲、备份、原子切换、即时和延迟验收、独立巡检、恢复设置；最终结果见 FINAL_ACCEPTANCE.json。
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T105452Z-durable-batches/verify-network.py
# sys1：正式版服务用户 Chrome 经 racknerd-104-ipv4 观测 104.223.77.152，匹配 Sub2 出口目录；不提交账号。
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T105452Z-durable-batches/final-check.py
# sys1：最终服务、错误窗口、备份/回滚、路由、批次 worker、JS hash、IP/分组目录回读；结果见 FINAL_ACCEPTANCE.json。
```
