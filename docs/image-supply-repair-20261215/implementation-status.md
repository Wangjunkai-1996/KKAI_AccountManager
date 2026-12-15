# 本地实施记录

## 2026 年 12 月 16 日恢复补充

以下补充更新原记录中的 C3/C4 边界。独立核查成功后，现已在同一事务内清除完整性暂停及其诊断，并把恢复时间、原暂停时间与固定原因码、冲突代次/次数、核对回执数量加密保存到现有 `store_meta`。每代只写一条独立审计记录；审计写失败时整笔恢复回滚，不新增表或迁移。

已结算且身份、操作和全部修订匹配的回执，按持久 `installed` 结果证明过去的安装：结果的接受/生效修订须匹配，凭据修订须为正且不超过当前版本。后续 `ready`、`quota_wait`、`reauth_required`、`review_required` 是当前健康状态，变化不再否定已经完成的同一安装。未知状态、未完成验证、身份/修订矛盾继续阻止恢复。

没有历史结果的旧任务保留原精确状态匹配及 `ready`/`quota_wait` 兼容；不补造历史，不借此允许重新授权或审核状态变化。明确矛盾的历史结果不能回落到兼容分支。恢复核查不修改绑定、历史或任务，不授予可调度性，也不放宽首次安装及自动重登的证据要求。

完整性暂停期间继续保存失效观察，但暂不创建增加管理修订的自动重授权任务，避免新意图阻止核查、核查又阻止任务执行。恢复后的普通扫描再按原可信失效证据与去重规则入队。缺少观察身份的失效账号仍不可调度、不自动重登。永久/终态标记、缺行、未决写入、过期快照和并发代次检查仍生效。

本轮新增状态矩阵、旧回执兼容、历史结果与修订反例、暂停恢复至重新授权的完整生命周期、身份/修订保护、审计失败回滚、重复完成不重复审计和持久回执不变检查。定向验证命令如下；发布结果另由当次 release 的验收证据记录，以下历史实施表不代表本次线上状态。

```sh
env GOTOOLCHAIN=local GOPROXY=off go test -race ./internal/store -run '^Test(ImageRecovery|ImageSupply|ImageOperationHistory|ImageDirectReauthorization|ImageBatchLoginQuotaUnknownRuntime)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test -race ./cmd/server -run '^Test(ImageRecoverySnapshot|ImageSupplySync)' -count=1 -timeout=90s
git diff --check
```

## 原始实施记录

2026 年 12 月 16 日。依据[验收矩阵](verification.md)对照基线 `104acfe` 和候选 `80795e1`。原 16 个文件均有对应改动，原始暂存保持不变。本记录只描述 AUTH 工作区，不代表已发布。

| 场景 | 本地结果 | 验证边界 |
| --- | --- | --- |
| A1–A3 | 已验证失败停止、熔断并发、资料续办、普通 Free 独立核对和历史重放 | 登录和核对分别保留证据，停止后无重试或人工待办 |
| B1–B3 | 已验证本轮邮箱阶段失败、申请回滚、未发送、404、错操作、精确回执、重放、旧任务隔离与原指令重试 | 使用结构化合成失败，未通过真实服务验证上游错误归类。申请仅影响生图绑定，保留主档 |
| C1、C5 | 验证了冲突去重、历史字段、配置变化、游标、缺行和 7 组并发交错 | 使用通道控制顺序，未运行竞态检测器 |
| C2 | 已区分可重放中断和存储故障，停写后定期只读核查 | 未实现故障后自动恢复写入，未验证进程崩溃前未持久化的暂停 |
| C3、C4 | 已实现独立只读核查、跨页版本和末次复读、本地精确回执和代次校验 | 当前实现保留完整性暂停。未实现自动解除和解除审计。仅在模拟响应中验证版本协议，目标端未修改 |
| D1–D3 | 已验证既有绑定的额度快照、未知与零、前后周期、时间边界及历史保留 | 直登首次安装仍执行原有校验。未上报额度不能单独确认首次安装 |
| E1、E2、F1 | 验证了清单、空页、状态提示、原操作时间线、重置显示和发布脚本校验 | 使用页面夹具与脚本合成数据，未做线上验收 |

## 定向复核命令

两组 Go 测试均通过。停写检查调整后又单独复验了对应的存储与服务端用例。三组页面测试初跑 29/30，修正清单变量遮蔽后单独复测清单通过，随后两页合计 15/15 通过。客户端测试和 Python 检查分别通过 1 项、6 项。格式与差异检查无输出。未运行仓库全量测试、真实登录或部署。

```sh
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^Test(ImageBatchLogin|ImageDirect|ImageLogin|RetireImageLogin|ImageSupply|ImageOperationHistory|ImageAccountReview|ImageRemoteAccount|ImageQuota|ImageRemoval|ImageRecoveryCheck)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test ./cmd/server -run '^Test(ImageDirect|DirectImageLoginFailure|ImageBatchLogin|ImageSupply|FreeAccountAPIReadOnly|ImageRecoverySnapshot)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^TestImageRecoveryCheck' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test ./cmd/server -run '^Test(ImageSupply|ImageDirect|DirectImageLoginFailure)' -count=1 -timeout=90s
go test ./cmd/server -run '^TestImageSupplySyncRoundOrdering$' -count=1 -v
go test ./cmd/server -run '^TestDirectImageLoginFailureAutomaticallyLeavesPool$' -count=1 -timeout=90s -v
node --test cmd/server/free-image-supply.test.cjs cmd/server/image-batch-login.test.cjs cmd/server/image-supply-quota.test.cjs
node --test cmd/server/free-image-supply.test.cjs
node --test cmd/server/free-image-supply.test.cjs cmd/server/image-batch-login.test.cjs
node --test cmd/server/client.test.cjs
python3 -B scripts/auth-free-release-check_test.py
gofmt -l cmd/server/image_recovery_snapshot.go cmd/server/image_recovery_snapshot_test.go cmd/server/image_snapshot_test.go internal/store/image_pool_removal_test.go internal/store/image_recovery_check.go internal/store/image_recovery_check_test.go internal/store/image_removal.go internal/store/image_removal_test.go internal/store/image_stop_test.go internal/store/image_supply_diagnostics.go internal/store/image_supply_diagnostics_test.go cmd/server/image_batch_login.go cmd/server/image_batch_login_test.go cmd/server/image_supply.go cmd/server/image_supply_client.go cmd/server/image_supply_sync_test.go cmd/server/image_supply_test.go cmd/server/plan_confirmations.go internal/store/credential_repair.go internal/store/image_batch_login.go internal/store/image_batch_login_test.go internal/store/image_login_progress.go internal/store/image_login_terminal_test.go internal/store/image_supply.go internal/store/image_supply_test.go internal/store/image_task_history.go internal/store/image_usage.go internal/store/plan_confirmations.go
git diff --check
git status --porcelain=v1 -uall
git rev-parse --short 'stash@{0}'
```
