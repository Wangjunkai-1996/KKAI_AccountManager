# AUTH 临时不可调度恢复：实施与验证记录

日期：2026-12-05。状态：实现、定向验证及独立代码审查完成；应用提交 `e9f2d27` 已推送 `origin/main` 并上线 sys1 `20261205T105227Z-temp-unschedulable`。发布门禁通过，生产自然清理样本仍待观察。[发布记录](evidence/20261205T105227Z-temp-unschedulable/release-result.md)。源码基线为 `523d34d55dbf7eba1e612e72c93c35e74692da31`。[开发规格](auth-temp-unschedulable-recovery-development-20261205.md)；[#17739 故障依据](401-recovery-diagnosis-20261205.md)。

## 实际行为

只修改 AUTH，复用 Sub2 现有 `DELETE /api/v1/admin/accounts/:id/temp-unschedulable`。同一账号锁内本轮 probe 成功后，核对当前身份、权限、临时限制及模型映射，最多清理一次，再新鲜读取。允许接口连带清除所有模型限流，不要求冷却原因匹配 503。

三个入口均已接入：

- 复活收尾：保留已写回的凭据结果和 marker，在本任务有权重新开启调度时清理；清理失败从原检查点续跑，不重复登录/apply。沿用既有任务权限语义，未引入新的“手动/自动来源”持久化字段。
- 延迟复检：保留完成后 30 秒、30 分钟的两个轮次锚点。新增清理受自动开关、设置代号及当前 scope 保护；有阻塞继续 pending，不能用 probe 成功直接宣称当前可调度。
- 常规巡检：从可信付费 OpenAI OAuth 绑定发现 active、schedulable=true 的有效 temp，不要求复活历史。扫描只入队，现有 worker 新增第五轮转槽，每次消费一个候选。

候选 queued/in-flight 共用去重与 100 个容量名额。失败记录保留绑定/凭据版本、失败计数和 nextEligibleAt；等待中的账号不占 FIFO，重复扫描和开关切换不重置同一版本的 Retry-After。完整本地账号/绑定枚举后剪除已失效的记忆，部分远端扫描失败不触发剪枝。无数据库迁移、新依赖、新服务或新定时器体系。

temp 已清但模型记录残留属于部分成功；有效限制按具体模型及 reset 判断。其他模型限制不被误报为全账号不可调度，过期记录不造成永久 pending，模型残留不触发单独 DELETE。无法确认的映射/字段继续显示待核对。账号有效期仅在 auto_pause_on_expired 开启时阻塞。

真实 SSE 凭据 401 仍经当前身份/版本、自动权限、原检测冷却和批次门禁进入既有检测链路。已知外层 401 包装并发 503 仅在精确结构匹配时归为暂态上游错误；真实失效、终态、工作区错误和管理认证失败仍保留各自处理。探测前后及清理后的模型映射变化会拒绝沿用旧探测结果。

## 代码落点

| 文件 | 职责 |
| --- | --- |
| [sub2_temp_unschedulable.go](../cmd/server/sub2_temp_unschedulable.go) | 公共清理、一次 DELETE、写后核对、调度条件及模型残留摘要。 |
| [sub2_temp_cleanup_queue.go](../cmd/server/sub2_temp_cleanup_queue.go) | 有界 FIFO、去重与退避记忆、当前身份/权限校验、普通巡检消费及 401 交接。 |
| [sub2_recovery.go](../cmd/server/sub2_recovery.go) | 复活收尾、最终状态摘要、第五轮转槽。 |
| [sub2_recheck.go](../cmd/server/sub2_recheck.go) | 延迟复检清理、阻塞延期、设置/scope 变化保护。 |
| [sub2_monitor.go](../cmd/server/sub2_monitor.go)、[sub2_monitor_coverage.go](../cmd/server/sub2_monitor_coverage.go) | 发现与统计候选、保留扫描当时绑定证据、完整本地枚举后的重试记忆剪枝。 |
| [sub2_import.go](../cmd/server/sub2_import.go) | 增加仅供扫描使用、不序列化的候选快照指针。 |
| [sub2_recovery_verify.go](../cmd/server/sub2_recovery_verify.go) | 窄范围包装 503 分类和固定脱敏消息。 |

## 验收与测试映射

以下新增测试名称前缀统一为 `TestSub2TempUnschedulable`；表中省略该前缀。已有恢复、身份与巡检回归另见验证命令。用例仅使用临时 SQLite、httptest 和受控 transport，不调用真实 OAuth、Sub2 或收费模型。

| 验收项 | 实际测试名后缀 |
| --- | --- |
| 复活顺序、允许连带清模型、清理失败续跑不重复凭据 | `RecoveryClearsBeforeEnable`、`RecoveryResumesSavedCredentials` |
| 人工暂停保护 | `RecoveryPreservesManualPause`、`MonitorGuards` |
| 原两轮锚点不变、两轮 passed 后新增 temp 仍能自动清理 | `RecheckPreservesTwoRounds` |
| 没有任何 recovery 历史的可信绑定 | `MonitorWithoutRecoveryHistory` |
| 自动开关、关闭再开启、scope、换绑、版本、工作区及退役/Free | `RecheckDefersUntilAutomaticEnabled`、`RecheckRejectsChangedProbeContext`、`MonitorGuards`、`MonitorProbeChanges` |
| 无 temp、过期/畸形字段、probe 更新普通 metadata、模型映射变化 | `SharedCleanup`、`SchedulingFields`、`MonitorProbeChanges` |
| 全局/overload/受控到期与实际截止时间 | `RecheckRetainsOtherBlockers`、`SchedulingFields` |
| 部分模型清理成功、过期及其他模型、不为残留重发 DELETE | `RecheckModelResidue`、`SharedCleanup`、`SchedulingFields` |
| DELETE 丢回包、读回失败、404/405、管理认证、重定向、超限/畸形 envelope | `RecheckDoesNotReplayAmbiguousDelete`、`SharedCleanup` |
| 真实 401 与 probe 自己写 error；失败结果过期不得送检 | `MonitorProbeChanges` |
| Retry-After 跨扫描及连续失败计数；超过 100 候选尾部公平 | `RetryAfterAcrossScans`、`QueueFairnessAndDedup` |
| 扫描与复检同时遇同账号、queued/in-flight 去重、忙账号不等待锁 | `MonitorAndRecheckShareLease`、`MonitorGuards` |
| 停止时取消请求、释放候选；重启重新发现并重新 probe | `StopCancelsProbe`、`RestartRediscovers` |
| 检测批次真实 INSERT 故障暂停派发；未配置服务不误暂停 | `CheckQueueFailure` |

另新增 `TestRecoveryVerifyWrappedConcurrency503`：实际字符串 SSE 与结构化 SSE 包装、明确失效/终态/工作区错误优先、错误正文回显与错误格式不能放宽判定。已有 `RecoveryVerify` 覆盖 HTTP 200/SSE 失败、截断、无成功终态及不回退到 `/test`。

## 实际验证命令与结果

以下为发布前实施阶段的验证，命令工作目录为 `/Users/tokk/Desktop/KKAI_AUTH`。未运行全仓测试或全仓 lint；后续精确提交构建与生产门禁见发布记录。

1. 测试发现通过，初次列出 16 个新功能顶层测试；后续补齐模型残留、写存储故障、并发账号锁与重启用例，当前为 20 个新功能顶层测试及 1 个包装分类测试。新增用例均在下述定向命令中实际执行。

```sh
GOPROXY=off go test ./cmd/server -list '^TestSub2TempUnschedulable'
```

2. 首轮组合回归失败（7.878 秒）：发现扫描在赋值 Imported 前筛候选导致空队列；另一个测试通过正常 API 在已持锁账号上换凭据，被现有账号锁正确拒绝。已将候选筛选移到 Imported 赋值之后，并通过 SQL 模拟外部进程更新版本，未放宽账号锁。命令如下，不能将这次运行记录为通过：

```sh
GOPROXY=off go test ./cmd/server -run '^Test(Sub2TempUnschedulable|Sub2RecoveryLogsInAppliesProbesAndRestoresSchedule|Sub2RecoveryPreservesManualPause|Sub2Recheck|Sub2Scheduler|Sub2Monitor|RecoveryVerify)' -count=1 -timeout=90s
```

3. 修复后新功能定向回归通过（1.754 秒）；受影响的巡检/调度与新功能竞态检查通过（79.145 秒）：

```sh
GOPROXY=off go test ./cmd/server -run '^TestSub2TempUnschedulable' -count=1 -timeout=90s
GOPROXY=off go test -race ./cmd/server -run '^Test(Sub2TempUnschedulable|Sub2Scheduler|Sub2Monitor)' -count=1 -timeout=90s
```

4. 独立复审补齐模型映射变化保护、401 交接写存储错误分类，并增加残留模型的真实复检测试。对应定向竞态检查分别通过（13.571 秒、7.137 秒）：

```sh
GOPROXY=off go test -race ./cmd/server -run '^TestSub2TempUnschedulable(SharedCleanup|MonitorProbeChanges)$' -count=1 -timeout=90s
GOPROXY=off go test -race ./cmd/server -run '^TestSub2TempUnschedulable(CheckQueueFailure|RecheckModelResidue)$' -count=1 -timeout=90s
```

5. 最终既有恢复/复检/身份/探测错误分类回归通过（14.222 秒）。测试范围包含本次新增公共流程影响的原恢复重试路径，而非只验证新 helper：

```sh
GOPROXY=off go test ./cmd/server -run '^Test(Sub2Recovery|Sub2Recheck|RecoveryVerify|RecoveryBinding)' -count=1 -timeout=90s
```

6. 补齐真实入口共享账号锁、重启重新发现，以及未确认绑定/linked marker/退役保护，定向竞态检查通过（13.454 秒）：

```sh
GOPROXY=off go test -race ./cmd/server -run '^TestSub2TempUnschedulable(MonitorGuards|MonitorAndRecheckShareLease|RestartRediscovers)$' -count=1 -timeout=90s
```

7. 改动范围的格式与空白检查通过，无输出：

```sh
git diff --check
gofmt -l cmd/server/sub2_import.go cmd/server/sub2_monitor.go cmd/server/sub2_monitor_coverage.go cmd/server/sub2_recheck.go cmd/server/sub2_recovery.go cmd/server/sub2_recovery_test.go cmd/server/sub2_recovery_temp_test.go cmd/server/sub2_recovery_verify.go cmd/server/sub2_recovery_verify_test.go cmd/server/sub2_temp_cleanup_queue.go cmd/server/sub2_temp_cleanup_queue_test.go cmd/server/sub2_temp_unschedulable.go cmd/server/sub2_temp_unschedulable_test.go
```

## 独立审查与剩余边界

三个模块交叉审阅：队列/巡检/调度、公共清理/协议、复活/复检入口。审查发现的两个可达问题已修复并定向验证：模型映射变化使旧 probe 失效；真正检测任务写存储错误必须暂停派发。修复后无未处理阻断项。此结论基于本地代码和受控测试，不等同于线上验收，也不保证没有未知缺陷。

Sub2 接口仍无 CAS：最后 GET 到 DELETE 之间，外部业务请求可以写入新限制；AUTH 无法仅靠账号锁消除此窗口。DELETE 还可能只警告 Redis/模型清理失败；读回证明可观测字段，不证明所有实例立即同步。失败 probe 自己可能把 status 写成 error，本功能不扩大为 recover-state；继续沿既有异常处理。

内存队列和 Retry-After 记忆不跨进程重启保存；重启重新读取当前远端状态及重新 probe。没有为本次功能修改数据库结构或 Sub2 代码。历史页通用到期展示的旧逻辑未做无关重构，新复检/完成摘要使用已核实的 auto_pause_on_expired 语义。

后续已完成 AUTH 发布及回退准备门禁，详见发布记录。未主动重登用户账号或制造真实 401/清理样本，未做生产流量/吞吐测试；观测窗口无自然清理终态事件，不能把部署成功等同于真实账号自动清理已实证。
