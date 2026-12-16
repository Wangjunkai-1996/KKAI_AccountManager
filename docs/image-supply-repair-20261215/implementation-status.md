# 跨页恢复修复实施记录

2026 年 12 月 16 日 · 本地实现 · 待部署

## 修复内容

普通完整同步已经逐页比较 `inventory_revision`，额度或生图变化不会改变这个成员与管理状态代次。旧恢复路径却依据随整份回执内容变化的 `snapshot_revision`，并在跨页时拒绝恢复。这样展示和额度变化会让已有完整性暂停一直留存。

现在暂停期间的普通完整同步同时保留全池恢复基线。同步成功后执行一遍独立恢复读取，检查每页库存代次和基线相同，并对比账号集合及恢复事务实际使用的身份、操作、管理修订和生命周期字段。额度、用量、持久复查计划 `next_check_at`（及其 `row_revision` 变化）、冷却、派发提示和摘要变化不会单独阻止恢复。`ready` 与 `quota_wait` 同属可恢复的活动状态。

分页版本变化、账号成员变化、操作或身份不符、非法游标、空证据、超时和 HTTP 失败都会丢弃整组证据。旧目标跨页仍拒绝，显式结束的单页兼容。核查通过后继续使用 `FinishImageRecoveryCheck`，它在现有本地事务中复核暂停代次、设置、绑定、操作回执和未决写入，再解除对应暂停并写原有审计。代码不会直接改暂停数据库字段。

## 验证

以下是本次定向检查。全量测试未运行。

```sh
go test ./cmd/server -run '^TestImageRecoverySnapshot' -count=1
go test ./internal/store -run '^TestImageRecoveryCheck' -count=1
go test ./cmd/server -run '^TestImageSupplySync(PaginationDiagnostics|RoundOrdering|ConflictPreservesIntegrityPause)$' -count=1
git diff --check
```

测试覆盖稳定多页、摘要变化、额度和用量修订推进、`ready` 到 `quota_wait`、库存代次变化、操作字段变化、旧目标兼容、游标错误、读取失败、超时与取消重启。恢复事务的独立本地检查仍由 `TestImageRecoveryCheckFences` 覆盖。

此前的 S6 大规模合成评估针对另一种恢复读取方案，并非生产发布条件。本次删除了该 opt-in 评估测试，保留直接检验当前恢复路径的定向用例。线上是否已恢复调度，须在部署后检查正常恢复事务产生的设置状态和同步时间。
