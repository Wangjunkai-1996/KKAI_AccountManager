# AUTH 首次交付修复发布记录

2026-11-30，生产切换于 09:37 UTC（北京时间 17:37），最终验收于 09:40:27 UTC 完成。

## 版本与来源

- 服务：sys1 的独立 `openai-login.service`，入口 `https://auth.kkrich.ltd`。
- 发布版本：`20261130T092741Z-first-delivery`。
- 应用提交：`1ce36d901593fa37059952c10f4cf2481f9483bc`，已推送 `origin/main`。
- 前一提交 `e958c35` 录入已在线上验证的生产基线，避免丢失此前巡检、生图诊断、累计出图卡片等功能。
- 构建源码通过该应用提交的 `git archive` 导出，未使用脏工作区。223 个源码哈希、4 个静态资源哈希和发布工具哈希见 [SOURCE.json](SOURCE.json)。
- Linux amd64 二进制 SHA-256：`7fab8f50364fd949a444c67905071f6a0f804655c55ae04d86db2d623efc4cae`。
- 上传归档 SHA-256：`00f00787cef293a9955193cec0ce68dbd339efad03f85ffff476384361c7324e`。
- 保留版本：`20261130T084500Z-account-cards`。SQLite 一致性备份 `/var/lib/openai-login/backups/accounts-before-20261130T092741Z-first-delivery.db`，0600，完整性检查通过；匹配密钥备份保留在服务器，未下载到此证据目录。

## 生产结果

候选与回滚版本均通过实际服务用户下的 Node、Playwright、Chrome 有头/无头验证。隔离候选关闭生产 Sub2 与自动恢复，验证数据库、管理员认证、静态资源和旧程序读取新库。账号 2305 在候选和正式环境分别完成一次真实 OAuth，均 `auto_deliver=false`，凭据持久化成功，Sub2 导入总数未增加。

切换前及停服后在途任务均为零。生产为 `active/running`、`NRestarts=0`，实际进程运行目标二进制；health、ready、Unix socket、有效 Nginx 路由及公网管理员认证边界通过。完整巡检与独立远端清单核对 45 个账号、0 个错误，正式 OAuth 后又完成有效巡检（本进程 scan_seq 2 → 3）。12 类错误聚合均为零。此前生图诊断、累计出图计数和三种排序通过只读验收。

自动供应通过带 revision 的正常 API 暂停并恢复：11 → 12 → 13。恢复后核对开关与 revision，并确认 `last_reconciled_at` 已晚于恢复时刻。恢复后累计出图从 657 推进至 658。未重放未知响应的修改请求。

交付只读核对覆盖全部修订（包括无导入行的任务），待确认原导入操作为 0、未决跨版本/只读核对意图为 0、最新未完成且未被恢复流程接管的任务为空，到期排队等待为 0。事故账号 AUTH 2502 仍为 `imported`，唯一绑定 Sub2 17653；未对它重新导入。存量 SQL 完整输出见 [DELIVERY_INVENTORY.json](DELIVERY_INVENTORY.json)，汇总见 [DELIVERY_ACCEPTANCE.json](DELIVERY_ACCEPTANCE.json)。历史 canceled/verifying 状态保留；已完成的恢复交接不计为当前排队。

`FINAL_ACCEPTANCE.json` 中回退就绪结论同时依赖独立全交付修订检查，不能只依赖其从导入表出发的历史查询。该结论仅描述验收时刻；未来回退前必须重新核对在途和待确认操作，并取得用户明确回退指令。未执行自动回滚，未覆盖业务数据库。

## 验证命令与结果

下列本地定向验证均通过。第一组最终记录：store 1.150 秒、server 18.550 秒、race 5.609 秒，前端 14 组通过；补充人工交付边缘修复后，重新执行相邻 store/server 范围并通过。

```sh
go test ./internal/store -run '^Test(AccountDelivery|QueueAccountDelivery|DeliveryOptions|Fingerprint|RetireLifecycleDeliveries|Sub2Missing)' -count=1 -timeout=90s
go test ./cmd/server -run '^Test(AccountDelivery|DeliveryScheduler|OldestDueDeliveryWait|Sub2Import|Sub2ManualImport|Sub2Missing|History.*Delivery|RunWithHistoryAutoDelivery|PendingCleanup|DeliveryOptions|Fingerprint|DeliveryEgress|Sub2Recovery)' -count=1 -timeout=90s
go test -race ./cmd/server -run '^Test(DeliveryScheduler|AccountDeliveryTripleLoginCreatesOnce|AccountDeliveryLostCreateReloginRestartReconciles)$' -count=1 -timeout=90s
node cmd/server/client.test.cjs
go test ./internal/store -run '^TestAccountDelivery' -count=1 -timeout=90s
go test ./cmd/server -run '^TestAccountDeliveryManualAfterLocalLogin' -count=1 -timeout=60s
python3 scripts/auth-stage-release_test.py
python3 scripts/auth-deploy-release_test.py
python3 scripts/auth_inspection_gate_test.py
bash -n verify-runtime.sh
git diff --check
```

从精确应用提交导出的源码目录运行，两个产物构建通过：

```sh
env GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOPROXY=off GOSUMDB=off go build -o /private/tmp/kkai-auth-delivery-n4dky9s7/openai-login-web ./cmd/server
env GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOPROXY=off GOSUMDB=off go test -c ./internal/login -o /private/tmp/kkai-auth-delivery-n4dky9s7/kkai-auth-login-smoke
```

发布执行命令均退出 0；runner 中完整记录具体参数、门禁和每步超时：

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -' < /private/tmp/kkai-auth-delivery-n4dky9s7/stage.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -' < /private/tmp/kkai-auth-delivery-n4dky9s7/execute-release.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -' < /private/tmp/kkai-auth-delivery-n4dky9s7/finalize-release.py
```

运行脚本保存为 [stage.py](stage.py)、[execute-release.py](execute-release.py)、[finalize-release.py](finalize-release.py)；使用的部署工具保留在 `operations/`。`PRODUCTION_SUPPLY.json` 是从已执行的卡片、供应最终检查及恢复检查生成的汇总，注明 `derived_from`，不代表额外执行了旧 `verify-supply.py`。

## 验收边界

完整仓库测试套件未运行。定向模拟已经覆盖连续登录只创建一次、手动双击、结果未知后的重启核对、现有绑定零创建、公平调度、存储故障及旧票据隔离。生产真实新付费账号的首次创建、唯一远端 ID、完整交付参数与延迟复检仍缺自然样本；本轮没有为验证而创建新 Sub2 账号。

远端本轮上传归档和临时解压目录已清理，线上版本、旧版本、Node/driver、SQLite 备份及密钥备份完整保留。证据仅包含脱敏状态、计数和内部 ID，不包含生产数据库、账号凭据或管理员配置。
