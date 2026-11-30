# AUTH 首次交付修复实施与验收

2026-11-30。对应 [已批准方案](sub2-first-delivery-repair-plan-20261130.md)。本文保留本地实现和模拟验收记录；随后已发布 `20261130T092741Z-first-delivery`，生产结果、完整门禁证据及仍需自然新账号样本验证的边界见 [发布记录](evidence/20261130T092741Z-first-delivery/verification.md)。

## 已实现

| 方案要求 | 落地行为与主要证据 |
| --- | --- |
| 首次创建授权接续 | 登录结果和新交付在同一事务提交；核对目的地、工作区、组织、冻结参数、既有授权和历史交付证据。连续三次登录仍由最新版本交付，旧任务记录 superseded_by。 |
| 未发送的真实操作复用 | 已建档未发送的导入复用 operation 和幂等键；仅最新明确授权允许刷新凭据，更新核对原版本、状态、操作号。覆盖建档后未 pin、pin 后两个中断位置。 |
| 未知结果可继续核对 | 最新交付持久化 reconcile_only 和原导入凭据版本；sending/confirming/unknown 只读核对。唯一远端 ID、身份、工作区和标记通过后冻结原绑定，再交给恢复执行器更新新凭据、探测、分组和调度。HTTP 成功但回执缺失也按未知结果处理。 |
| 手动首次导入 | 本地 intent_revision 与真实 operation 分离；无真实导入行时不制造 operation。事务内重新检查当前凭据、套餐、票据。双击复用同一收据，旧修订不能领取或回写。旧 nonce 只在显式操作、历史/绑定/身份均允许时转换。 |
| AUTH-only 后手动交付 | AUTH-only 本身不派发新凭据；随后显式手动交付可以核对并引用原未知操作。已被版本变化取消的旧交付也不会被复活，而是生成新的精确意图。 |
| 历史保护 | 已完成后解绑、反向 recovery.delivery_id 交接、远端删除、退役、独立管理工作区、身份冲突继续阻止盲目创建。合法远端删除重导会重置新字段并提升修订。身份冲突不能通过下一次登录或参数变化清除。 |
| 统一公平调度 | 单后台入口轮转 delivery、legacy import、cleanup；每次推进一笔就释放共享 gate。按固定 ID 上界分页，跳过忙账号，持续新任务不会挡住旧页。启动扫描、提交与最外层账号锁释放后唤醒、2 秒兜底。 |
| 暂停与停止 | 账号忙不计业务失败；永久领取/检查点故障停止派发，临时读取锁/超时等待后续扫描。legacy 不领取已有交付归属的导入，也不能绕过暂停。等待共享 gate 可被服务关闭取消。OAuth 恢复 worker 保持独立。 |
| 精确状态与回执 | GET/POST 使用具体任务、凭据版本、修订；反向找回已提交但未回写的恢复任务；核对旧操作不唤醒新操作。页面分开显示关联状态与交付状态，缺回执或读取失败不伪装成排队。 |
| 可观测性 | 首次领取/检查时间、排队修订起点、账号忙次数、错误码、被替代任务；history 返回最老到期等待及本进程共享 gate 等待次数/毫秒。日志不输出原始 SQLite 错误或凭据。 |

## 定向验收命令

所有网络请求均指向本地测试服务；SQLite 为临时隔离库。没有使用生产账号做重复导入实验。

```sh
go test ./internal/store -run '^Test(AccountDelivery|QueueAccountDelivery|DeliveryOptions|Fingerprint|RetireLifecycleDeliveries|Sub2Missing)' -count=1 -timeout=90s
go test ./cmd/server -run '^Test(AccountDelivery|DeliveryScheduler|OldestDueDeliveryWait|Sub2Import|Sub2ManualImport|Sub2Missing|History.*Delivery|RunWithHistoryAutoDelivery|PendingCleanup|DeliveryOptions|Fingerprint|DeliveryEgress|Sub2Recovery)' -count=1 -timeout=90s
go test -race ./cmd/server -run '^Test(DeliveryScheduler|AccountDeliveryTripleLoginCreatesOnce|AccountDeliveryLostCreateReloginRestartReconciles)$' -count=1 -timeout=90s
node cmd/server/client.test.cjs
git diff --check
```

最终结果：存储层通过（1.150 秒），服务端范围通过（18.550 秒），race 范围通过（5.609 秒）；前端 14 组检查通过，diff 检查通过。早期回归中两项旧测试依赖双 worker 或 AUTH-only 自动刷新旧导入的旧语义，已改为核对策略函数与显式交付授权，并重跑上述最终范围。

覆盖了三连登一次创建、手动双击一次创建、已有唯一远端账号零创建、丢失/不完整回执后重登与重启零额外创建、旧操作结果迟到、恢复交接中断、三类持续积压轮转、33 个忙账号后的分页、持续新 ID、启动/通知/漏通知、等锁取消、同页领取故障暂停、存储读取故障与前端旧票据隔离。完整仓库测试、构建和生产发布未执行。

## 存量盘点与发布边界

发布前使用一致性备份或在线只读连接运行 [盘点 SQL](sub2-delivery-inventory.sql)，以每个账号/目的地最新任务和原操作为粒度审核。查询不读取密码、TOTP、访问令牌、刷新令牌或加密载荷。结果按以下原则操作：

- `confirm_original_operation`：只核对原操作，不能另行创建。
- `explicit_first_import_review`：刷新页面后，从带具体票据的首次导入入口处理；服务端仍校验历史证据。
- `existing_binding_or_recovery`：沿原绑定/恢复任务核对；#2502 已有恢复记录，不作为新建样本。
- `review_hold`：按错误码处理身份、历史、远端删除或人工决策，不能批量解除保护。
- `queued_or_retry`：等待新调度器推进，并观察领取时间与等待原因。

迁移只增加带默认值的列，旧库读取不自动授予创建权；旧 nonce 也不会在启动时自动转换。**旧程序能够读取新库，不等于它能安全接管新状态。** 回退前停止派发并核对所有跨版本 queued 和 reconcile_only 操作；旧执行器不理解只读核对授权，不得直接接手这些未决任务。按 AUTH 的 [systemd 发布手册](../SYS1_DEPLOYMENT.md) 保留程序版本和一致性备份，准备明确的回退指令。

生产验收仍待实际发布：隔离候选关闭生产 Sub2、当前存量只读清单、真实新样本的唯一远端 ID/分组/出口/并发/有效调度、即时与延迟复检。发布时需要重新取得这些证据，不能用本地模拟结果代替。
