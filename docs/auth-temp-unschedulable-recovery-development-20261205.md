# AUTH 临时不可调度自动恢复开发规格

日期：2026-12-05。状态：本地实现、定向验证及独立审查已完成，尚未发布；实际结果见 [实施与验证记录](auth-temp-unschedulable-recovery-implementation-20261205.md)。适用仓库：KKAI_AUTH；源码基线 `523d34d55dbf7eba1e612e72c93c35e74692da31`。故障事实见 [#17739 排查记录](401-recovery-diagnosis-20261205.md)。

## 1. 已确认的目标和取舍

**只修改 AUTH：在本轮 Sub2 探测成功后，发现临时不可调度就调用现有清理接口，再读取当前状态。** 接入复活收尾、延迟复检和常规巡检，覆盖复活成功很久后再次出现的临时限制。

用户已明确接受清理接口同时清除模型级限流。因此执行清理不要求错误原因必须匹配 `503`，也不因存在模型级限流而拒绝。成功探测、当前账号归属和有效操作意图仍是必要条件。

本期复用现有 Sub2 API、AUTH worker、账号锁和扫描轮转。新增一个小的共享处理模块及有界内存候选队列；不新增数据库表、外部服务、定时器体系或通用任务框架。常规清理不创建登录尝试，不重复写回 OAuth 凭据，不增加“复活次数”。

仅修改 AUTH 能自动补偿临时限制，不能阻止 Sub2 再次因上游响应设置限制。不得宣传“永不再次冷却”或“完全消除上游 401/503”。

## 2. 已核实的接口契约

接口核对来源为本机 Sub2 精确提交 `da2c61c021d0ade5dfe769e31594a830df149ded`，目录 `/Users/tokk/Documents/Codex/2026-08-09/li/work/sub2api-v0.2.27-kkai`。这是此前现场对应的契约基线，不替代未来发布前的版本发现。

| 操作 | 接口 | 本期用途与边界 |
| --- | --- | --- |
| 新鲜账号详情 | `GET /api/v1/admin/accounts/:id` | 核对身份、状态、temp 时间、模型限制及其余调度条件；复用 `withSub2StatusFresh`，不使用历史页缓存作为写入依据。 |
| 探测 | `POST /api/v1/admin/accounts/:id/probe` | 复用现有 SSE 解析与模型配置，以成功终态确认本轮凭据可用；HTTP 200 本身不代表探测通过。成功不会自动清运行状态。 |
| 清临时限制 | `DELETE /api/v1/admin/accounts/:id/temp-unschedulable` | 清数据库 temp 时间/原因、Redis temp 缓存、整个 `extra.model_rate_limits` 及接收请求进程的 runtime block。模型限制的连带清除是用户已接受的行为。 |

DELETE 不负责修改 `status`、`error_message`、人工 `schedulable` 开关、全局 `rate_limit_reset_at`、`overload_until` 或账号到期时间。不能用 `/recover-state`、`/clear-error`、`/clear-rate-limit`、`/test` 或重写凭据代替它。

DELETE handler 没有 If-Match、版本、原因或截止时间条件；读前校验到 DELETE 之间仍存在并发窗口，AUTH 账号锁不能锁住 Sub2 业务请求。写后读回不能证明没有清掉窗口内新增的限制。接口的 Redis 删除和模型限制清理还可能只记 Warn 后返回成功；不能仅凭 200 认定所有实例、缓存及模型状态均已同步。

**探测不是完全只读。** Sub2 `/probe` 会更新部分额度信息，HTTP 401 路径还可能写 `status=error`。因此探测后必须重新读取状态；成功不代表先前的 error 已被清除。只清 temp 的本期功能不能把 error 自动改为 active，相关情况继续进入既有异常处理并如实显示原因。

源码定位：Sub2 `backend/internal/server/routes/admin.go:429`、`account_handler.go:3038`、`ratelimit_service.go:2345`；AUTH [探测协议](../cmd/server/sub2_recovery_verify.go#L296)、[新鲜状态读取](../cmd/server/sub2_recovery.go#L1285)。行号以本规格基线为准，实施记录应更新至最终位置。

## 3. 公共处理流程

三个入口调用同一个小函数完成“检查 temp → 最多一次 DELETE → 新鲜读回”。原入口负责取得账号锁、完成探测及验证自己的任务归属；共享函数统一清理请求、结果分类和读回，避免三个分支各写一套规则。不要仅凭一个可由旧任务传入的 `probeOK=true` 跳过本轮探测。

执行顺序：

1. 取得现有 `AcquireAccountRecovery` 账号锁。复活和延迟复检入口已持锁，直接复用，不重入。忙账号结束本次调度机会，留待后续处理。
2. 读取最新本地账号、绑定与远端详情。核对当前目的地、AUTH ID、唯一远端映射、绑定行/操作号、凭据版本、平台类型、工作区/身份和生命周期资格；复用现有身份校验，不能复制一个宽松版本。
3. 本轮调用 `/probe` 并等待成功终态。若调用者已经在同一处理过程、同一锁和同一版本下完成探测，不重复发第二次。
4. 探测后重新读取并核对身份、版本、权限和当前状态。正常清理要求 `status=active`、`error_message` 已知且为空。人工暂停、停用、终态、缺失、换绑或身份未知均不清理。
5. 最新 `temp_unschedulable_until` 是可解析且尚未到期的时间时，最多发送一次 DELETE。null/已到期表示当前没有 temp 阻塞，直接判断最终状态；格式错误按未知处理，不能当作已经解除。原因只用于脱敏诊断，不是清理白名单。
6. DELETE 后立即新鲜 GET，重新验证绑定、版本及状态。temp 时间为空且原因已清时，确认临时禁调度字段已清；同时 `extra.model_rate_limits` 为空/按契约不存在时，才可确认模型限制记录也已清除。temp 已清但模型记录残留属于部分清理成功，按下述规则判断实际影响；不为模型记录单独重复 DELETE。temp 仍有效、字段畸形、身份改变、读回失败或响应不明时保留待核对/待重试状态。没有执行 DELETE 的已到期 temp 不要求补发删除来清除历史字段；仅剩原因字符串时显示字段残留，不把它当作有效 temp。
7. 再按当前全局限流、过载、到期及所探测模型的限制判定可观测调度条件。到期仅在 `auto_pause_on_expired=true` 且账号 `expires_at<=now` 时构成阻塞；这是账号有效期，不是 OAuth token 的 expires_at。不能直接照搬当前历史页无条件判断到期的实现。字段缺失/畸形时保持未知；读回只能证明可观测字段，不能证明所有调度实例立即可用。

### 模型记录残留与部分成功

模型限制须按具体模型 key 和未来的 reset 时间判断，不能把非空 `extra.model_rate_limits` 等同于有效限制，更不能等同于全账号不可调度。契约依据为 Sub2 `backend/internal/service/model_rate_limit.go:24–47`。沿用本轮探测的模型及已核实的对应关系，仅解析本期需要的限制字段；映射或字段不能确认时保持未知，不在 AUTH 重建 Sub2 调度器。

- temp 已清、仍有有效模型限制时，摘要为“临时禁调度已解除，部分模型限制仍存在”。仅剩过期条目时，显示历史记录残留，不能据此永久 `pending`。
- 延迟复检 `passed` 表示本轮探测成功、账号通用调度字段符合条件、所探测模型没有可确认的有效阻塞；其他模型的有效限制仍须保留展示，不能把一次 probe 扩大为“所有模型均可用”。所探测模型仍有限制时等待其 reset；模型对应关系未知时使用既有待处理/有界退避语义。
- 常规巡检只为有效 temp 入清理队列。temp 已清后，模型限制按正常状态展示及原复检处理，不新建模型专用修复队列，不为模型残留、历史原因或过期记录重复 DELETE。

探测本身可以更新远端 `updated_at`，因此不要求整行时间戳在探测前后不变；应比较绑定/版本、人工状态及本次 temp 的原因和截止时间等相关字段。探测期间出现另一条冷却记录时结束当前清理授权，下一轮重新核验。

候选队列及持久记录只保存必要的 ID、绑定快照和版本等调度元数据，不能保存 AT/RT、管理密钥、原始远端 DTO、上游响应正文或完整冷却原因。处理过程中允许临时解析和比较相关字段，结束后丢弃；对外使用现有固定错误码/中文摘要。

### 调度开关和操作权限

- 常规巡检及后台延迟复检新增的 DELETE 受自动恢复开关、服务暂停、当前目的地和相应 scope/owner 权限约束；执行前以及 DELETE 前均复核。关闭开关后可以按原行为观察，不能再新增自动清理写入。
- 显式交付或用户手动恢复的收尾，沿用该任务已有意图和范围，不改写其开关语义。
- 常规巡检/延迟复检仅处理 `schedulable=true`。`active + schedulable=false` 保持人工暂停保护。
- 复活收尾是例外：账号通常正处于本任务暂停的 `schedulable=false`。只有原任务允许恢复调度、暂停检查点和恢复 marker 均成立时，才在开启调度前清理；不能把临时暂停误认为人工停用，也不能凭存在历史任务绕过暂停来源校验。
- 原本要求保持停调的账号不自动清理、不重新开启调度。

## 4. 三个入口的改动

### 4.1 复活收尾

位置：[sub2_recovery.go](../cmd/server/sub2_recovery.go#L920)。顺序为新凭据写回及 marker 核对 → 现有探测 → 写后身份/runtime 校验 → 清理 temp 并读回 → 原有分组及开启调度流程 → 最终新鲜详情。

清理失败使用已有阶段/重试记录保存进度。已成功的 `result_credential_attempt_id` 和凭据写回 marker 必须保留；下次从已保存的凭据阶段继续，不能因 DELETE/读回失败再登录或重复 apply。新增清理错误不能归类为 `CredentialInvalid`。

原登录/写回完成的历史事实继续保留。当前仍有全局额度或过载时，使用“凭据已更新，等待额度/过载恢复”等真实摘要，不能显示“当前已可调度”；开启调度的旧保护逻辑保持有效。

### 4.2 延迟复检

位置：[sub2_recheck.go](../cmd/server/sub2_recheck.go#L96)。保留原 30 秒、30 分钟复检安排、父任务完成时间和独立复检记录。

成功探测后执行同一清理流程。只有当前归属有效、temp 结果已核对且本轮模型的可观测调度条件通过时才保存 `passed`。清理结果未知、账号通用条件仍阻塞或所探测模型仍受限时保留 `pending` 并写原因/下一次时间；其他模型的限制按第 3 节展示，不因此误判全账号不可调度。不能提前消耗第二轮，也不能倒改父任务为失败。

有限流/过载或本轮模型限制等明确截止时间时按阻塞时间安排下一次检查，避免冷却期间反复探测；对本轮检查有效的多个阻塞尚在持续时采用最晚的已知截止时间。账号明确到期、人工停用等非时间等待问题使用现有取消/待处理语义。字段无法判定时沿用有界退避，不猜测截止时间。

### 4.3 常规巡检

位置：[sub2_monitor.go](../cmd/server/sub2_monitor.go#L285)、[sub2_monitor_coverage.go](../cmd/server/sub2_monitor_coverage.go#L27)。从现有按绑定轮转的状态读取结果中发现 `active + schedulable=true + 有效 temp` 的候选。覆盖有可信绑定的合格付费 OpenAI OAuth 账号，不限于最近 30 分钟，不要求有已完成的 recovery task。

不要扩大 `sub2_inspection_observer` 的 error 清单或改变其 `error_ids/findings` 完整性契约，也不要伪造检测失败或重开已 passed 的复检行来借用执行资格。

**扫描只入队，worker 做探测和清理。** 扫描总预算为 30 秒，现有探测最长 90 秒；禁止在扫描遍历中逐账号同步探测。

采用 service 内 FIFO + 去重集合，容量常量初始取 100，queued 和 in-flight 均占用同一个 `(destination, AUTH account ID)` 去重键。只保存 ID、绑定快照、版本、扫描序号和设置代号；同一目标已有候选时不追加、不复用旧探测结果。绑定更换时执行者拒绝旧快照，由后续扫描发现新候选。

扫描序号为每轮扫描使用的 `ScanSeq`，扫描结束后递增供下一轮使用（跨 monitor 实例以实例标识区分），仅用于同轮去重，不能要求排队候选始终等于最新扫描序号。现有 `monitorGeneration` 仅在自动恢复开关实际改变时递增，不能冒充扫描序号，也不代表 scope 未改变。候选保存设置代号，消费及写入/交接前重新校验并读取当前 scope；关闭后再开启也须丢弃旧意图候选，由新扫描发现。新队列不能修改原 30 秒/30 分钟复检安排。

队列满不阻塞扫描，也不计为处理成功；采用轮转入队游标，让未接纳候选下轮优先，禁止每轮从最小 ID 重新占满。FIFO/pop、去重和游标必须有明确锁归属；锁仅用于内存操作，不能跨网络或存储调用持有。

[processNextWork](../cmd/server/sub2_recovery.go#L186) 在原四类工作之外增加一个清理槽，每次至多消费一个候选，然后让出轮转。空队列、忙账号、开关关闭、已失效候选均应让原任务继续。每账号每扫描序号至多派发一次，不自行即时重新入队；失败消费释放 FIFO 名额，后续扫描仅在退避到期后重新发现。候选的网络请求受服务取消和单次有界上下文约束。

队列之外保留当前有效绑定的小型重试记忆：绑定/版本标识、失败次数、`nextEligibleAt` 及必要的最近派发序号。入队和派发都检查 `nextEligibleAt`；重复扫描、重复唤醒或开关切换不能为同一绑定/版本重置未到期的等待时间。复用 `recoveryRetryDelay(failure, previousFailures)`，首次传 0，再增加失败次数；基础退避最长 1 小时，更长的有效 `Retry-After` 优先，不能再次截为 1 小时，沿用现有解析上限 86400 秒。到达 `nextEligibleAt` 只解除等待，不能同时清零失败次数；处理结果确认成功或绑定/凭据版本实质改变后才重置。

未到期项不占 FIFO 的 100 个名额，防止连续失败账号饿死队尾。重试记忆以当前合格绑定集合为边界，在成功完整枚举本地绑定后剪除已删除/替换项；部分枚举失败不能当作账号不存在，也不能为限制内存而提前遗忘仍适用的 `Retry-After`。

进程重启丢弃内存候选及重试记忆，由新的扫描恢复发现；先检查新鲜远端截止时间，未知的原 `Retry-After` 无法跨重启保留，这是不新增持久表的明确边界。新处理始终重新 GET 和 probe，不能从一个丢失的 DELETE 回执恢复为“继续发送 DELETE”。该队列不提供跨重启 exactly-once 保证；其恢复依据是当前远端状态和重新获得的探测证据。

## 5. 失败分类与重试

| 结果 | 必须行为 |
| --- | --- |
| 探测成功，存在有效 temp | 按公共流程清理并读回，新增登录/apply 次数为零。 |
| 探测成功，没有有效 temp | DELETE 次数为零；直接核对其余调度状态。 |
| 新鲜状态与扫描时不同、人工关闭、绑定/版本变化 | 本次停止写入，按原入口报告变化；由后续当前状态重新决策。 |
| 管理 HTTP 401/403 | 管理认证/权限问题；不能作为账号失效、不能触发重登。 |
| SSE 明确凭据失效 | 复活收尾继续原失败处理；延迟复检继续 `QueueAccountRecoveryFromRecheck`；新增清理 worker 重新验证身份/版本和自动检测权限后，提交现有 `queueRecoveryChecks(..., false)`，经原自动检测完成入口恢复，不绕过本地检测和授权门禁。 |
| 超时、429、普通 5xx、明确的包装并发 503 | 暂态失败，不清理、不创建本轮重登；遵守 Retry-After 和原退避。 |
| DELETE 非成功、响应丢失或超时 | 本次最多发一次 DELETE；先尽力用新鲜 GET 核对，下一处理机会必须重新 GET、重新 probe、重新校验才可能产生新清理请求。禁止 HTTP 层自动重放。 |
| DELETE 返回404/405 | 不把清理接口不存在直接判为账号删除；用原账号详情及可信404路径核对，能力不支持时固定分类告知并保留状态。 |
| DELETE 200，但 temp 仍有效或读回未知 | 不报已解除；延期核对，不紧密重复 DELETE。 |
| temp 已清、模型记录残留 | 记录部分清理成功；按具体模型和 reset 判断有效限制，过期条目不阻塞；不为模型残留单独重发 DELETE，按第 3 节决定展示及复检状态。 |
| 官方删除/停用、工作区问题、Free/退役、可信 404 | 复用现有生命周期/用途分流和清退门禁；清理功能不能另建一条放行路径。 |
| 读存储暂态失败/真正写存储失败 | 复用既有延期与停派分类，不把普通远端故障升级为整个服务存储暂停。 |

新增清理 worker 的失败交接也必须重新授权：probe 返回真实凭据 401 后，重新 GET 并确认同一绑定/凭据版本，复核自动开关、设置代号、scope、`automaticRecoveryAllowed`、已有检测冷却及活跃批次后才可送检。不能用旧 probe 失败在换绑、新登录、关闭开关或切换 scope 后启动新检测。此处允许同一身份/版本下的 active 或 error 进入原检测门槛，因为 `/probe` 自己可能写 error；不能要求仍为 `active + temp`，也不能放行 disabled、人工停调或生命周期终态。

### 探测错误中的包装 503

AUTH 当前 [SSE 错误分类](../cmd/server/sub2_recovery_verify.go#L164) 可能将包装在 401 中的并发 503 归为 `CredentialInvalid`。本期在该分类处补一个狭窄例外：对已知包装结构 `authentication failed (status=503): {"error":"Too many concurrent requests"}` 识别为 `upstream_error`，`CredentialInvalid=false`。

例外只从受约束的结构化错误字段解析；真实 `token_revoked`、停用/删除、工作区等明确代码仍优先。不能对任意包含 `503` 的正文、被回显的用户内容或所有 `authentication_error` 放行。此规则用于**失败探测的去向**，不是成功探测后清理的原因白名单。

Sub2 的失败 probe 可能已将账号写成 error；后续即便 probe 成功，DELETE 也不能清 status/error。必须读回发现并进入现有 error 处理/待处理展示，不得偷偷扩大为 `/recover-state`。本规格不承诺修复所有 Sub2 error 状态。

## 6. 最小代码组织与质量约束

| 文件/模块 | 修改职责 |
| --- | --- |
| 拟新增 `cmd/server/sub2_temp_unschedulable.go` | 小型共享清理函数、候选队列及一次消费；固定结果/错误分类。实装若已有合适模块可合并，避免为一个实现创建接口层。 |
| `cmd/server/sub2_recovery.go` | 复活收尾接入；现有 worker 的第五轮转槽；队列生命周期。 |
| `cmd/server/sub2_recheck.go` | 成功探测后的清理与可观测调度判定；保留原轮次/重试/父任务语义。 |
| `cmd/server/sub2_monitor.go` | 从已验证状态发现候选，统计接纳/延期结果；保留扫描完整性和轮转预算。 |
| `cmd/server/sub2_recovery_verify.go` | 包装 503 的窄错误分类；复用现有响应上限和脱敏错误。 |
| 相应既有测试文件及拟新增 `sub2_temp_unschedulable_test.go` | 从三个真实入口验证行为；扩展 scheduler 和 monitor fixture，包含 temp 与模型限制字段。 |

只有已完成这一功能所需的改动进入实现。数据库结构、Sub2 源码、凭据格式及外部依赖保持本期边界。不要为了借用重登/复检框架创建假的恢复任务、修改已完成复检行或重复累计登录次数。

质量要求：

1. 共享状态显式加锁，队列边界有断言；不产生无界 goroutine、不持锁做网络调用、不在单 worker 中等待繁忙账号释放。
2. 所有远端调用携带上下文、认证、大小上限及响应语义检查；复用现有 transport，DELETE 无自动重试。API body/秘密不进入错误文本、日志或本地队列。
3. 所有远端写入前后保留原身份/版本/权限校验，已有人工意图和 scope 约束不得放宽。只补充成功后的临时状态清理能力。
4. 新逻辑能解释“凭据可用”“临时限制已解除”“当前可调度”的不同事实。使用现有状态摘要与日志承载结果，不新增整套前端页面或告警系统。
5. 日志仅记录固定事件名、AUTH/Sub2 ID、目的地标识、入口、结果码和耗时；每个候选一次终态日志，记录队列满/忙/清理未知等固定计数，避免健康账号重复刷屏。
6. 不保证最后 GET 与 DELETE 的原子性，不以写后读回声称完全排除并发误清。保持已有非原子 Sub2 接口边界，并在后续实现/发布记录中如实说明。

## 7. 验收矩阵

全部先在临时 SQLite、httptest Sub2 服务和替身登录器上验证。新增用例统一使用 `TestSub2TempUnschedulable` 前缀，并在实施记录列出实际测试名；表中每行至少有实际入口断言，不能只测 parser/helper。

| 场景 | 必须断言 |
| --- | --- |
| 复活写回后仍有 temp | 顺序为 apply → probe 成功 → DELETE → GET → enable/最终 GET；登录和 apply 各一次。 |
| 清理阶段失败后恢复任务重试 | 复用结果凭据及 marker；重试先读回和新 probe，登录/apply 计数不增长。 |
| 原 30 秒/30 分钟复检遇 temp | 清理后再判定；轮次锚点不变，第二轮未被普通扫描提前消耗。 |
| 两轮都 passed 后又出现 temp | 常规扫描仍能入队并清理；无新恢复任务、无重登、原 passed 历史不被重写。 |
| 合格可信绑定但没有 recovery 历史 | 依据绑定与当前凭据身份可处理；不伪造 recovery task。 |
| 无 temp、已到期 temp、异常时间格式 | 前两者 DELETE=0，未知格式不能报已解除；不因残留原因字符串触发写入。 |
| 有模型级限流且 probe 成功 | 允许 DELETE；确认已接受的连带模型限制清理，不被旧保护规则拦住。 |
| 全局限流/overload/受控账号到期仍存在 | temp 可按规则解除，但保留其他状态，不能显示当前可调度；不新增重登。另测 `auto_pause_on_expired=false` 时不误判到期阻塞。 |
| 人工停调/disabled/关闭自动开关/暂停scope | 无授权 DELETE=0，schedulable 开关保持；当前任务自己暂停的复活收尾另有通过用例。 |
| 探测前后换绑、换凭据、远端唯一映射冲突 | DELETE=0；不能使用旧 marker 或旧 probe 成功授权。 |
| 真实凭据401、管理HTTP401、包装并发503 | 三类分别走既有检测恢复、管理配置错误、暂态退避；包装503不新增登录。 |
| /probe 导致 status=error，随后测试成功 | 不用 DELETE 冒充已恢复 active，不偷偷调用更宽的清理接口。 |
| HTTP200但SSE失败/截断/无成功终态 | 不清理，不能把HTTP成功当凭据可用。 |
| DELETE回包丢失、已成功但读回超时、重复唤醒 | 当前消费至多一次DELETE；下次从GET开始，temp已清则零DELETE，不复用旧probe。 |
| DELETE200但temp仍在/模型清理失败 | 前者延期；后者报告 temp 清理成功与模型残留，不为模型再发 DELETE；不报整体完全恢复。 |
| 模型仅过期条目/其他模型有效限制/探测模型仍受限 | 过期条目不导致永久 pending；其他模型限制不误判全账号；探测模型有效限制按 reset 延期，未知映射不虚报通过。 |
| DELETE404但详情200、探测自己更新updated_at | 前者不能误标账号删除；后者不能仅因时间戳变化错误拒绝同一次清理。 |
| 失败401返回前换绑、换凭据、关开关或切scope | 清理 worker 不提交新检测/复活；同身份同版本且 probe 自己写 error 的合法情况仍能进入原检测门槛。 |
| 扫描和延迟复检同时遇到同账号 | 账号锁互斥；queued+in-flight去重；后执行者先GET，已无temp时不再DELETE。 |
| 超过100候选、前部连续失败、慢probe | 扫描不被probe阻塞；尾部最终获调度，原四类工作继续推进，队列永不越界。 |
| Retry-After=3600及多轮扫描/重复唤醒 | 同一绑定/版本在一小时截止前不重复 probe；另测7200秒不被截成一小时；未到期项不占 FIFO，后续候选正常推进，失败的绑定枚举不清掉退避记忆。 |
| 连续失败跨退避到期/成功/凭据更新 | 等待到期不清失败计数，下一次失败继续增长退避；确认成功或凭据版本变更才重置。 |
| 多次扫描及关闭再开启自动恢复 | ScanSeq 每轮推进，monitorGeneration 只表示设置变化；旧设置代号候选失效，同一绑定未到期退避仍保留。 |
| 队列非空时服务停止/重启 | 无遗留goroutine，取消可收尾；新进程由扫描发现，重新验证后处理。 |
| 回归当前缺失、Free、终态及用途分流 | 沿既有链路处理，清理入口无越权写入或自动重建。 |

并发顺序用通道、受控 transport 或显式调用编排，避免真实长 sleep；测试不得访问线上账号或调用真实付费模型。

## 8. 验证命令和完成标准

**本轮文档属于 L0：只核对源码/接口、审阅文档、检查链接和 diff，不运行应用测试。** 后续实现跨模块并涉及 worker 并发，需定向功能回归及 race 验证。以下是实施阶段计划命令，当前未执行，不是已通过的证据。

```sh
# 实施后先确认新测试确实存在，输出不可为空；随后逐项对应验收矩阵。
GOPROXY=off go test ./cmd/server -list '^TestSub2TempUnschedulable'

# 新功能与三个直接入口/调度的相关回归；预期在90秒超时界内。
GOPROXY=off go test ./cmd/server -run '^Test(Sub2TempUnschedulable|Sub2RecoveryLogsInAppliesProbesAndRestoresSchedule|Sub2RecoveryPreservesManualPause|Sub2Recheck|Sub2Scheduler|Sub2Monitor|RecoveryVerify)' -count=1 -timeout=90s

# 新队列及相邻调度的定向竞态检查；预期在90秒超时界内。
GOPROXY=off go test -race ./cmd/server -run '^Test(Sub2TempUnschedulable|Sub2Scheduler)' -count=1 -timeout=90s

git diff --check
```

上述时间是实施前的预算，首次执行前核对本机依赖/编译缓存和以往耗时；若预计超过5分钟或无法判断时长，按用户规则先说明命令、原因及时间并取得批准。不要运行 `go test ./...`、全仓 lint/build 或无关包测试作为额外安心检查。若实际改动触及原 store 逻辑，再增加对应存储定向用例并说明原因；通过后不重复执行输入未变的检查。

交付完成必须同时满足：三个入口都实现、矩阵有实际测试名与结果、独立代码复审无未处理阻断项、没有秘密输出、未改变真实401/人工暂停/生命周期门禁、测试和diff记录完整。实现记录须明确尚未验证的边界，不能以“代码质量最佳”替代证据。

## 9. 发布与回退边界

实施完成后只构建/发布 AUTH，沿项目维护中的 AUTH 发布流程处理隔离候选、运行时、在途任务、备份、即时/延迟验收和回退；本开发文档本身不构成部署授权，也不替代发布门禁。Sub2 只复用已存在接口，无需随本功能发布。

上线前核实运行中的 Sub2 仍提供上述接口契约。正式环境优先观察自然发生的候选及脱敏处理记录；没有真实触发样本时如实记录业务验收尚无样本，不人工制造401或重登用户账号。运行健康、一次200、一次probe成功都不能单独代表自动清理闭环已经验收。

无数据库迁移，内存队列不构成数据库回退负担；旧版将丢失新增自动清理能力。已经发出的远端清理不会因回退重新施加，回退不能恢复被清掉的临时/模型限制。版本回退仍须沿项目在途和运行时门禁，不自动回滚。

## 10. 开发前文档交付记录（历史）

以下记录对应开发前的文档交付阶段；后续已按用户授权完成本地实现，当前代码与验证结论以实施记录为准。

本轮只新增开发规格、更新文档入口及诊断记录中的后续决策引用。业务代码、数据库和生产状态未修改。架构/调度、接口/错误分类及完整规格均已独立复核，未发现未处理阻断项；已补齐跨扫描退避、设置代号与 scope、401 失败交接授权、模型残留部分成功及错误分类回归范围。文档可以进入实施，不代表代码质量或生产验收完成。

文档检查在仓库根目录执行，以下三条命令均无空白错误输出。第一条退出码为 0；两条 `--no-index` 退出码为 1，表示新文件与 `/dev/null` 有差异，并非空白检查失败。新文档未跟踪，因此单独检查，不以普通 diff 的空输出代替新文件检查。

```sh
git diff --check
git diff --no-index --check -- /dev/null docs/401-recovery-diagnosis-20261205.md
git diff --no-index --check -- /dev/null docs/auth-temp-unschedulable-recovery-development-20261205.md
```

以下本地链接检查已通过，共 14 处，包含源码行号锚点；文档索引仅检查本轮新增入口，未扩展审计历史内容。检查命令及 stdin 脚本如下：

```sh
python3 - <<'PY'
from pathlib import Path
import re
from urllib.parse import unquote
paths = [Path('DOCS_INDEX.md'), Path('docs/401-recovery-diagnosis-20261205.md'), Path('docs/auth-temp-unschedulable-recovery-development-20261205.md')]
count = 0
for path in paths:
    body = path.read_text()
    if path.name == 'DOCS_INDEX.md':
        body = body.split('## 生图任务历史与发布隔离', 1)[0]
    for link in re.findall(r'\[[^\]]*\]\(([^)]+)\)', body):
        target, _, anchor = unquote(link).partition('#')
        if not target or '://' in target:
            continue
        resolved = (path.parent / target).resolve()
        assert resolved.is_file(), f'{path}: missing {link}'
        if re.fullmatch(r'L\d+', anchor):
            assert int(anchor[1:]) <= len(resolved.read_text().splitlines()), f'{path}: invalid line {link}'
        count += 1
print(f'PASS: {count} local links, including source line anchors; index checked only for this task entry')
PY
```

应用定向测试、race、完整套件和构建均未运行；业务功能尚未实施，真实 Sub2 清理、生产触发样本及发布验收留待后续实施/发布阶段。第 8 节命令是实施计划，不能当作已通过结果。
