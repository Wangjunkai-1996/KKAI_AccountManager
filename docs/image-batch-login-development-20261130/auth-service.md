# AUTH 管理服务与回执一致性

> 2026-11-30 状态更新：本地代码与定向联调已完成，详见[实施记录](implementation.md)。下文保留设计规格和验收要求；真实登录、出图、发布与实际回退构建尚未验收。

本文供 AUTH 服务端和测试负责人使用。以下两个 HTTP 接口及来源分流属于拟开发内容。现有管理会话、服务生命周期、单号持久状态和生图端回执提供运行边界。[总方案](../image-batch-login-plan-20261130.md) · [存储与迁移](auth-storage.md)

## 管理 HTTP 边界

在 `runServer` 现有生图路由旁注册 `POST /api/image-supply/login-requests` 与 `POST /api/image-supply/login-requests/query`，处理器建议置于拟新增的 `cmd/server/image_batch_login.go`。复用该实例的 `imageSupplyService`，经过 `corsMiddleware` 和最外层 `admin.wrap(mux)`。外层校验 Host、Origin、Sec-Fetch-Site 和管理员会话，写方法要求精确同源。未登录 API 返回 401，跨源返回 403，响应保持 `Cache-Control: no-store`。查询也是 POST，使用相同会话和来源检查。[路由与服务装配](../../cmd/server/main.go) · [管理员会话](../../cmd/server/admin_auth.go)

解析复用 `confirmationBody` 的 JSON 媒体类型、32 KiB 总量、单对象、顶层字段白名单及重复键检查。现有 `imageFields` 会把每个允许键都作为必填；有可选字段的 DTO 应直接取 `confirmationBody` 返回的原始字段，再显式验证必填、类型、非 null 及成组关系。每个接口单独列出允许键，拒绝尾随 JSON。固定错误体不拼客户端字段名、字段值或依赖错误原文。[现有解码](../../cmd/server/plan_confirmations.go) · [生图 API 处理器](../../cmd/server/image_supply.go)

| HTTP 结果 | 服务端与页面的约定 |
| --- | --- |
| 202 | 单号持久事务已经提交。返回原请求键、有效操作、来源、修订和当前任务状态。 |
| 200 | 同键重放返回原回执。健康绑定或在途任务通过短事务记录关联。返回原受理决定及当前绑定状态，跳过资料改写。 |
| 400／405／413／415 | 请求形状或类型错误、方法错误、超限、媒体类型错误。两项重试比较字段要求同时出现，比较的是当前控制修订。 |
| 409 | 同键内容冲突、修订过期、资料需核对、账号写锁忙、管理员暂停／移除或来源资格冲突。账号忙时返回短 `Retry-After`。仅返回固定原因及允许披露的当前状态。 |
| 410 | 官方终态或人工退役返回 `account_terminal`。 |
| 503 | 配置错误、系统熔断或存储不可用时停止继续提交。单行是否已受理由其持久回执确认。 |

受理成功响应为 `{success,replayed,receipt}`；同键精确重放才把 `replayed` 设为 true。业务错误返回固定 `code`、中文 `message` 及适用的安全定位字段。外层同源拒绝可返回纯文本 403，前端按 HTTP 状态处理。

查询接收 1–100 个互不重复的合法请求键，只读取本地 SQLite。返回 `{success,as_of,items}` 并保留输入顺序，每项为 `{request_key,found,receipt}`。成功读库但没有对应记录返回 `found=false,receipt=null`，读库失败整次返回 503。即使前一次 HTTP 超时后立刻查询为空，请求仍可能正在提交。再次核对沿用原键；明确失败产生的新意图携带原操作和控制修订。

查询和导出采用白名单 DTO。原操作原因及证据时间、替代操作号按证据返回，主档已移除时邮箱为 null。尚无目标快照时，当前 `binding_operation_id`、`binding_state`、额度、时间和观察分类为 null，当前 `accepted_revision/active_revision/credential_revision` 为 0。`binding_managed_revision` 描述当前本地意图，`managed_revision` 描述请求关联的原操作。`stale` 和允许动作由服务端判断。[共享字段契约](contract.md)

进度从原操作的 `task_state` 和 `task_phase` 联合投影，阶段使用现有 `login/apply/verify/review`。拟新增的 `image_tasks.last_reason` 保存该任务的安全诊断，作为 `task_reason` 返回；无证据为 null，未知原因归一为 `unknown_error`。现有任务 `reason` 仍是 enroll／reauthorize 等意图。`SettleImageTask` 当前只将错误原因写在绑定上，实施时需在同一事务更新该任务诊断，其他取消／恢复／阶段成功分支同步维护。开始新尝试或成功推进时清除旧临时诊断，被替代后保留原诊断；迟到 worker 仍须通过领取权和版本检查。即使从未交付目标，网页登录失败也能正确显示且不会误用后来绑定的原因。

原操作证据写入拟新增的 `image_tasks.result_json`。只保存 `outcome`、`reason`、`observed_at`、`accepted_revision`、`active_revision` 和 `credential_revision`。对外 `operation_outcome` 取 `unknown`、`installed`、`paused`、`removed`、`validation_failed` 或 `superseded_unconfirmed`。原 `disposition` 始终维持 `accepted`、`already_bound` 或 `already_running`。操作与现意图关系另用 `relation=current|superseded`、`superseded_by_operation_id` 表示。更高版本取代旧操作时保留曾经证明的 `installed`，只有缺少原操作生效证据时才填 `superseded_unconfirmed`。额度归属当前 `binding_operation_id` 指向的绑定快照。

## 生命周期与隔离

`runServer` 打开历史库后创建登录服务及 `newImageSupplyService(history, service, sub2Importer)`。后者读取私有管理客户端配置，核实 source／target，并创建取消上下文。现有 `Start` 对已配置客户端启动 `login`、`control` 两条循环，各一个 worker；`Stop` 取消上下文、等待两者退出并关闭空闲 HTTP 连接，退出后才可关闭数据库。新 handler 接受或查询单号持久任务；服务重启时从已有检查点恢复。查询需要保持在管理客户端缺失但 SQLite 可读时也能给出已有回执。[服务与两条循环](../../cmd/server/image_supply.go) · [服务关闭顺序](../../cmd/server/main.go)

`executeLogin` 继续使用 `AcquireAccountRecovery`、`acquireRecoveryLoginSlot` 和 `LoginWebImageWithProxiesContext`。账号租约覆盖资料读取到结果保存，浏览器槽位在外部登录结束后释放。现有 `imageLoginProxy` 虽挂在 `sub2ImportService` 上，函数只委托给 `savedLoginProxy`，不读取实例字段或调用 Sub2。直登入口无需检查 Sub2 凭据、绑定、分组或服务可用性。T01 使用未配置 Sub2 的服务启动形态覆盖这条依赖边界。[执行入口](../../cmd/server/image_supply.go) · [现有网络选择函数](../../cmd/server/sub2_recovery_egress.go)

| 现有职责 | 本次需覆盖的保护 |
| --- | --- |
| `ClaimImageTask`、`checkImageTaskTx`、`CheckImageTask` | 按绑定、来源、意图修订和领取代数核对当前工作。自动开关、系统暂停、单号管理员暂停分别判定。输入资料更改与停机取消后，迟到的 worker 无权推进过期阶段。 |
| `SaveImageLoginResult` | 成功结果只进入单号任务的加密暂存。存储前复查所用资料修订、账号及有效意图。当前普通套餐观察或 Sub2 状态不得被这个回调写成成功。 |
| `executeControl`、`MarkImageTaskSent`、`ReconcileImageAccount` | 新写入前读取该账号的真实远端版本，复查当前意图和系统门禁。发送检查点表示结果可能未知。相同操作的已接收回执需等待生效；每个完成结果必须归属原任务。 |
| `storageError`、`SetImageSupplyStatus` | 存储故障暂停本实例的写工作，数据库读失败须明确暴露不可用。成功拉取完整列表只证明连通性及实例身份；维护回执、迟到批量成功和用户查询均不得清除登录熔断。 |

现有 `ReconcileImageAccount` 的熔断恢复条件接受熔断后创建的非自动成功任务。改为查询实际任务行的 `breaker_trial`（拟新增，默认 0）。只有当前熔断期间由管理员显式发起的既有单号诊断动作可以设置为 1。批量任务、自动任务及历史迁移任务均为 0，关联现有任务也不得提升标志。诊断豁免仅对应登录熔断，不跨越来源／目标不匹配、持久化失败、账号永久屏障或独立的管理故障。恢复时核对诊断操作身份、创建时间、当前熔断窗口，以及该操作精确生效的健康回执。回放更早或无关回执应保持熔断。[熔断和回执结算](../../internal/store/image_supply.go) · [已有单号诊断测试](../../internal/store/image_supply_test.go)

## 未决操作和来源

控制循环需在当前控制任务及 `superseded_pending` 之间公平轮替，按到期时间及稳定顺序做有界扫描。进程重启后继续扫描。旧项只查和归档，冻结载荷不再派发。点查为空或仍为较低修订时保留旧结果未知，新意图可正常处理。远端已接受更高修订时将旧项结算为 `superseded`。已收到同一旧操作的回执时只归到原操作，单独记录实际生效状态。暂停或移除依照其自身更高管理版本收敛，较新授权失败时仍保留两个操作各自的结果。核对停机恢复、清理和账号退出时都能识别这两个新增状态。[当前控制循环](../../cmd/server/image_supply.go) · [目标版本行为](image-service.md)

| 决策位置 | 来源和证据要求 |
| --- | --- |
| `imageActions`、`ApplyImageSupplyAction`、`reconcileImagePlanTx` | 老绑定保留 `auth_free`。新来源 `direct_image` 的有效证据来自目标确认的个人工作区和套餐。重复提交不改变来源。其他工作区的普通套餐变化不覆盖已确认的个人证据，同一工作区的可信冲突交复核。 |
| `ReconcileImageAccount`、`enqueueImageAccountReviewsTx`、`enqueueImageReviewTx`、`CreateImagePlanConfirmation` | 来自直登绑定的套餐、身份或工作区冲突保留目标原观察，转该绑定复核。避免由实时回执或定时扫描派生普通 OAuth 复核。活动凭据的认证失效按绑定、生效管理修订、目标凭据修订去重。 |
| `RetireImageLoginAccount`、`markOfficialUnavailableTx`、`finalizeOfficialUnavailableTx` | 普通入口沿用已有正版本条件。独立来源没有普通成功历史时可以记录零版本，但须核对所属身份和当前主档快照。来自已安装凭据的远端终态另查可信端点、当前网页用户、工作区和版本。证据不足只停止并复核该绑定，已确认的目标屏障继续生效。 |
| `handleHistoryCredentials`、`PatchAccountCredentials`、`processCredentialRepair` | 资料维护显式选择 `image`、`sub2`、`none`。拟新增的生图修复记录关联原操作和当前控制修订，随资料更新事务提交。有可能已派发的旧工作应保留待核对记录；重启后仍能查到该决定。兼容旧请求与 `auto_continue=false`。双用途账号的单次修改只触发其所选择的下游。 |

源码落点见[生图存储与对账](../../internal/store/image_supply.go)、[网页登录终态](../../internal/store/image_login_terminal.go)、[生命周期清理](../../internal/store/lifecycle_policy.go)、[资料维护处理器](../../cmd/server/credential_repair.go)和[资料修复记录](../../internal/store/credential_repair.go)。

### 资料维护的当前依赖和消费者隔离

`handleHistoryCredentials` 当前对所有 `auto_continue` 请求检查全局 `accountRecoveryService` 及其 Sub2 登录能力、暂停和关闭状态。保存后也只调用 `accountRecoveryService.notify()`。拟通过服务装配向处理器提供当次目标对应的依赖。先映射 `continuation_target`，再按目标做可用性检查及通知。仅 `sub2` 走现有 Sub2 检查；`image` 检查生图服务及该绑定的门禁；`none` 只依赖资料写事务。资料维护原入口仍用其既有 16 KiB 上限。缺省目标兼容现有 `auto_continue`，二者显式冲突返回 400。提交 `image` 时成组校验 `expected_image_operation_id`、`expected_image_revision`，后者对应绑定控制修订。无生图绑定时先用 `none` 保存，回到原页面重新提交。

当前 `PatchAccountCredentials` 在事务中用 `!account.IsFreeLocal()` 限制旧续跑，且 `ClaimCredentialRepair` 只按状态／到期时间选记录。前者的旧 Sub2 限制需按目标限定；后者须在查询和领取更新内核对 `continuation_target`，让 `sub2RecoveryService.processNextCredentialRepair` 只取得 `sub2`。新生图消费者在现有后台循环处理其自身的 `image_queued`、`image_waiting_receipt` 等持久修复行，按账号、修复版本及 `image_task_id` 校验操作归属。重启时从库读回，通知只用于提前唤醒。旧操作未知时保留只读归档，不能阻塞更新后的控制意图。消费者提交结算前再次核对修复行版本／目标／任务，旧操作的迟到结果不能消费新修复。仅保存的行无下游消费者。T13 应分别让 Sub2 和生图服务不可用，断言另一用途的合法修复与单纯保存仍按其自身依赖处理。[HTTP 处理与 Sub2 消费者](../../cmd/server/credential_repair.go) · [修复登记和领取](../../internal/store/credential_repair.go)

## 隔离验收

使用临时 SQLite、`httptest`、可阻塞的服务替身和假的目标私有管理服务。记录每项用到的操作号、修订、调用计数及状态，不记录输入正文。各测试的明确终点如下。

| 总方案用例 | 断言 |
| --- | --- |
| T01、T02、T10 | 给出预设的身份及套餐证据。正、零、未知额度分别保留；无普通历史时普通 OAuth、普通成功事务和 Sub2 交付的计数均为零。 |
| T03、T04、T05、T16、T17 | 同键异载荷冲突；同键重放和已在途关联维持原修订；超时后查询能恢复原结果。测试有效和过期会话、跨源、重复键、尾随对象、错误类型、超限、读库失败及错误体脱敏。 |
| T06、T07、T08 | 分别卡在结果暂存前、发送检查点之后及远端提交之后，更新资料或取代操作后恢复。旧操作不能再次提交，较新操作能推进，迟到回执只归原操作。 |
| T09、T11、T12 | 同版本认证失效只归档一次；可信终态与失效证据不可混用。验证自动开关、独立系统暂停、单号显式诊断和批量回执的区别。 |
| T13、T14、T18 | 双用途资料分别保存、指向生图或指向 Sub2。覆盖升级前任务、资料修改、重启及兼容回退，检查重放不会消耗同一修复决定两次。 |
