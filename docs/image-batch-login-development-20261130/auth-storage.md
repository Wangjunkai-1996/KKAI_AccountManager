# AUTH 存储与账号生命周期开发说明

> 2026-11-30 状态更新：本地代码与定向联调已完成，详见[实施记录](implementation.md)。下文保留设计规格和验收要求；真实登录、出图、发布与实际回退构建尚未验收。

本文供维护 SQLite、资料修复和生图回执的开发者使用。以下字段、状态与检查均为拟实施设计。实现目标是让同一个 AUTH 账号的普通用途和生图用途各有可核实的来源，使资料改动、进程重启或晚到回执都不能把一个操作的结果写到另一个操作。总体用户流程见[实施方案](../image-batch-login-plan-20261130.md)。

## 迁移和版本

当前 `Open` 设置单个 SQLite 连接、外键与 WAL，在初始化生图表后执行终态资料清理和任务恢复。账户资料修复表由恢复任务迁移提前创建。将跨表增量迁移放在 `migrateImageSupply` 完成之后、`convergeTerminalCredentials` 和恢复流程之前。迁移在同一事务内检查列、增列、回填和核对约束。首次回填按列新增执行，二次启动保留生产修订。任何一步失败都应中断打开数据库并回滚该次迁移。[启动顺序](../../internal/store/store.go) · [修复表初始化](../../internal/store/account_recovery.go) · [既有增列示例](../../internal/store/credential_repair.go)

| 拟新增列 | 默认与回填 | 主要读取方 |
| --- | --- | --- |
| `accounts.login_credentials_revision` | 非负整数，默认 0。已有非空密码密文的记录回填 1，已清密行保留 0。首次实际保存资料进入 1。 | 资料修改与生图任务比较本次输入所对应的本地版本 |
| `image_bindings.enrollment_source` | 非空文本，默认 `auth_free`，限 `auth_free/direct_image`。老绑定全部沿原来源处理。 | 展示、动作、回执与用途变更 |
| `image_tasks.enrollment_source` | 同上。操作行捕获登记时的来源，回执行关联的来源以有效操作为准。 | 任务结果归属 |
| `image_tasks.input_credential_revision` | 非负整数，默认 0。升级前已登记的普通来源任务允许沿原验证收敛，升级后新建且需要输入资料的任务必须带正值。暂停、移除及纯回执行无需输入修订。 | 发现修改后的旧输入，阻止旧结果进入新任务 |
| `image_tasks.result_json` | `TEXT NOT NULL DEFAULT '{}'`，只给实际操作行写入受限的无密结果。已迁移历史行、回执行及尚未取得证据的操作保留空对象。 | 通过请求回执读取原操作已证实的历史结果 |
| `image_tasks.last_reason` | `TEXT NULL`，实际操作最近一次已知的固定诊断码。迁移保持 NULL，回执行保持 NULL，历史任务的旧诊断无法从当前绑定可靠还原。 | 按回执行的 `effective_task_id` 读取原操作的 `phase` 和 `last_reason`，分别返回 `task_phase` 和可空的 `task_reason` |
| `image_tasks.breaker_trial` | `INTEGER NOT NULL DEFAULT 0 CHECK(breaker_trial IN (0,1))`。旧行、回执行、批量受理和自动任务均为 0。仅经单号诊断入口在当前登录熔断期间显式创建的实际任务可写 1。 | 领取、写入和结算时验证当前熔断的单号诊断资格 |
| `account_credential_repairs.continuation_target` | 限 `none/sub2/image`。默认按原写入口兼容设置为 `sub2`。迁移时，已取消的历史修复按无需续跑处理，在途普通修复继续其原语义，完成记录保留既有结果。 | 决定哪个处理器可以领取 |
| `account_credential_repairs.image_task_id` | 可空，关联生图操作行；沿用原有 `recovery_task_id` 表示 Sub2 恢复任务。 | 修复动作重启后的归属与去重 |

普通成功历史版本 `source_auth_version` 可以是 0。目标侧 `credential_revision` 标识已安装或轮换的网页凭据。绑定的 `managed_revision` 标识对目标的意图，`control_revision` 用于管理员操作比较，`claim_generation` 用于识别失去领取权的旧执行者。各字段按自己的事件递增，回执 API 明确 `expected_revision` 指向 `control_revision`。[现有约束与查询](../../internal/store/image_supply.go)

保留绑定三元组唯一约束、请求键唯一约束、每绑定一个活跃任务的部分唯一索引，以及失效观察去重索引。操作行与回执行继续满足原表互斥的字段约束。旧操作的只读核对状态拟为 `superseded_pending`，最终为 `superseded`，两者均处于活跃索引之外。查询只使用状态、到期时间及任务 ID 时，先复用现有 `image_tasks_due`。只在查询计划确有需求时补专用索引。[表结构](../../internal/store/image_supply.go)

扩展 `imageTaskColumns`、`scanImageTask` 和精确回执查询，使其能读取实际操作行的 `breaker_trial`。诊断登记事务核对当前登录熔断窗口、账号和操作，在插入新任务时写 1。批量将旧自动操作转为手动继续、同键重放和关联已有任务保持其原标记。旧行上仅有创建时间或 `automatic=0` 不构成诊断授权；如需恢复，管理员可通过已有单号诊断入口重新发起。

领取、写入和成功结算均以当前熔断窗口为准。仅对已获诊断授权、创建时间严格晚于当前窗口开启且仍是该账号当前意图的操作开放登录熔断下的诊断；同时核对来源、目标实例、存储状态、独立管理故障、账号终态和暂停。时间相等或窗口已经变化时按普通任务门禁处理。精确操作和版本验收健康后，`ReconcileImageAccount` 在结算事务再次校验诊断授权和当前窗口，才清除登录熔断；其他操作的迟到成功回执仅更新自身结果。[现有熔断和任务实现](../../internal/store/image_supply.go) · [共享契约](contract.md)

## 账号资料写入与互斥

| 现有写入点 | 开发要求 |
| --- | --- |
| `UpsertCredentials` | 当前直接更新同邮箱三项资料。改为受账号互斥保护的短事务，只有实际变化才推进修订。 |
| `beginAttemptLocked` | 现有普通入口和同账号租约持有者已经取得账号所有权。调用事务内更新逻辑，不再申请第二次锁；保留普通登录与历史写入的原子性。 |
| `PatchAccountCredentials` | 在现有账号租约内更新明确提供的字段，并在同一事务记录修订、续跑目标及关联任务。空字段的清除以显式维护操作为准。 |
| `finalizeTerminalUnavailableTx` | 官方终态及人工废弃共用的清密事务，实际清除仍存在的输入时推进一次修订。启动时重复收敛不得令版本不断增加。 |
| `DeleteAccountByID` | 主档物理删除前继续调用 `retireImageBindingsTx`；旧绑定的后续清理依据原账号 ID。相同邮箱重新建档仍使用新身份，不可由旧操作清理新行。 |

账户资料更新点及清密见[主档](../../internal/store/store.go)、[修复](../../internal/store/credential_repair.go)、[生命周期](../../internal/store/lifecycle_policy.go)。`account_check_batches.proxy_cipher` 属于检查批次配置，具有独立生命周期。[检查批次](../../internal/store/account_checks.go)

资料比较在服务端受保护的事务内进行，沿用各字段已定义的处理规则，密码字节按提交值比较。加密使用随机 nonce，两次相同输入的密文可以不同。异常只记录固定错误码。无变化的资料、查询、关联既有操作三种情况都不推进输入版本。

普通入口在 `activeMu` 下短暂登记规范化邮箱，立刻释放互斥量，保留账号所有权；既有账号恢复租约以相同邮箱表排斥冲突。新账号还没有 ID，写事务以规范化邮箱取得相同所有权，入事务后再检查主档是否出现、已有 ID 是否与先前读取的一致。等待数据库连接时不持有 `activeMu`。已有租约的调用约定应在函数签名或注释里标出。单连接下事务内的查询一律使用 `tx`，不能通过 `s.db` 再申请连接。[账号写入与删除的锁顺序](../../internal/store/store.go) · [账号恢复租约](../../internal/store/account_recovery.go) · [队列事务](../../internal/store/queue.go)

## 请求回执与提交顺序

1. 对已知请求键先按版本核对摘要。已有记录返回原 `disposition` 和原操作；内容冲突用固定冲突码。请求键的公共命名空间由所有入口共同约束，旧无密管理操作继续沿用原摘要。
2. 新重试带原操作 ID 与控制修订，成组校验。短事务中先核对比较条件，再判断能否关联当前健康绑定或有效在途任务；关联只写回执行。系统故障时仍允许查询数据库已有回执，读库失败与查无请求键分别返回。
3. 需要修改主档或绑定时，在账号所有权和同一事务中重新判定请求、账号身份、终态、暂停与版本。整笔提交要么产生完整的账号、意图、操作与回执，要么全部回滚。并发对同键的插入出现唯一冲突时，在结束失败事务后重读胜出的记录、校验摘要。归属未知时保留原键，以便恢复查询。
4. 实际操作行保存业务意图；回执行保存 `request_key/request_hash/effective_task_id`，`reason` 持久化初次受理分类。异步回执总能由原键找到原操作。来源或目标配置更换时，已有键不能被同名新实例重新消费。

拟在 `Open` 持有已有库密钥时派生独立的请求摘要子密钥，存于进程的 Store，关闭或重启后由同一库密钥重建。存储带版本的 HMAC，固定编码参与同键比较的请求字段、接口用途、实例及重试比较字段，使用常量时间比较。摘要验证失败只返回同键冲突。DTO、日志和导出都不公开摘要、密文、原请求或任何认证资料。测试通过替身值覆盖同键异载荷、密钥不匹配、旧无密摘要及跨实例误用。[密钥生命周期](../../internal/store/store.go) · [现有幂等操作](../../internal/store/image_supply.go)

查询先取回执行指向的实际操作，再读取当前绑定。原操作结果从 `result_json` 解析，只允许 `outcome`、`reason`、`observed_at`、`accepted_revision`、`active_revision` 和 `credential_revision`，其中 `reason` 为已知固定码。空对象返回 `unknown`。当前额度、状态和检查时间来自绑定快照，响应携带对应 `binding_operation_id`。替代关系按原操作与最新意图的比较返回，历史结果仍归原操作。额度字段只随当前绑定返回。

当前 `SettleImageTask` 将诊断写到绑定，实际操作的 `reason` 是登记时的意图，`currentImageTask` 还通过它识别重新授权。拟将 `last_reason` 加入原操作查询，在既有状态更新事务中同步维护。只允许经过白名单映射的固定码；无法识别的依赖错误归入固定通用分类，禁止把响应原文、自由文本或未知字段值写入。目标结果的 `operation_reason` 仍只取确证结果中的原因。[任务查询与结算](../../internal/store/image_supply.go)

| 状态更新点 | `last_reason` 的归属和更新 |
| --- | --- |
| `SettleImageTask` | 与任务进入退避、需处理或被明确取消的状态同时提交脱敏诊断。保留现有操作号、阶段、领取代数、当前管理修订的比较；比较失配时旧执行者无权刷新诊断。 |
| `MarkImageLoginStarted`、`SaveImageLoginResult`、控制阶段成功推进 | 真正开始新的尝试或成功推进时清除上一次临时原因。简单查询和只读核对不会启动新尝试。 |
| `ReconcileImageAccount` | 目标明确给出需处理结果时，将已映射原因写入精确操作。成功验收后清除当次临时诊断，同时按上述规则保存 `result_json`。之后的维护观察归当前绑定。 |
| 取消、替代、启动恢复 | 当前操作收到可信取消原因时按操作写入。因后续意图被替代的旧行保留已有诊断，其替代关系另行记录。重启将仍在运行的任务移回待恢复队列时，保留已有明确诊断；若记录新中断原因，仅使用既有固定码 `interrupted`。已结束和已被替代的操作不参与这次恢复改写。 |

## 替代操作、只读核对和清理

现有 `enqueueImageTaskTx` 会取消同一绑定的旧活动任务并置空载荷，`ClaimImageTask` 与 `SettleImageTask` 又只认当前绑定修订。实施时必须同时调整这三处及 `ReconcileImageAccount`，否则旧操作虽然留有行，也无法在重启后结算。[任务与回执](../../internal/store/image_supply.go)

| 已有证据 | 一个事务内的变更 | 恢复与展示 |
| --- | --- | --- |
| 旧工作未派发 | 停止旧工作、清理载荷、使旧领取代数失效；按明确的维护意图登记后续任务 | 旧结果只能记为输入变更或已替代 |
| 已记录发送检查点，远端结果未知 | 旧任务移至 `superseded_pending`，清除不再可派发的秘密，保留无密操作号及管理修订。同时落实最新意图并释放单活索引位置 | 单独扫描到期的未决旧操作，与普通控制工作交替推进；只允许点查与记录证据 |
| 目标仍显示旧操作 | 精确核对实例、账号、操作号和版本。只有验收结算证据可以写入旧操作的 `result_json`。 | 新意图继续推进。晚回执不能覆盖最新意图、解除人工暂停或重置系统熔断 |
| 点查缺席或只见更旧版本 | 回读成功只能说明这次读取未看到该操作，继续保留结果未知 | 后续高版本意图可独立推进。已有本地接收证据但目标快照倒退时，沿既有回退保护停写核实 |
| 点查确认目标已接收更高版本 | 将旧任务结算为 `superseded`，清除到期时间。仅在尚无已证实结果时记 `superseded_unconfirmed`。 | 高版本阻挡迟到的低版本写入。已证实的安装、暂停、移除或验收失败结果继续归原操作 |

当前和旧操作均在结算事务内保存结果。目标准确匹配该操作并确认接入后记 `installed`，包括首次额度为零的已验收记录。精确匹配并确认管理意图生效后记 `paused` 或 `removed`，确认初次验收失败后记 `validation_failed`。待验收、传输超时及只看到发送检查点的操作仍保留空结果。仅拥有历史操作号不足以确定其验收状态。

启动恢复只将真正的 `running` 改为待恢复。未决旧操作跨重启保留自己的状态，扫描按到期时间和 ID 有界、公平推进，失败更新下次检查时间。删除主档及永久移除时立即清除凭据载荷，保留原实例、原账号 ID、原操作号、管理修订及受限的 `result_json`。新任务在网络活动期间不得持有数据库事务。

## 来源、资料修复与终态

`auth_free` 继续按已验证的普通成功记录判定资格。`direct_image` 的当前可用性依据目标安装结果，普通历史为零与其他工作区新产生的普通版本均属可处理状态。仅当两端证据能归属到同一人、同一个人工作区并发生真实冲突时，按该生图绑定进入复核。在 `reconcileImagePlanTx`、`imageActions`、`checkImageTaskTx`、`enqueueImageAccountReviewsTx` 和 `CreateImagePlanConfirmation` 一并检查来源。确认个人 Free、额度已知、凭据归属匹配后，按现有目标回执判定 `ready` 或等待状态。认证观察只属于其当前生效管理版本及目标凭据版本。普通工作区证据不能静默变更直登来源。[资格、复核与已安装身份](../../internal/store/image_supply.go) · [普通 Free 列表口径](../../internal/store/free_accounts.go)

资料维护的续跑目标由发起动作明确指定。`sub2` 继续走现有修复队列及绑定比较。`none` 只保存资料。`image` 在同一事务记录生图任务引用、修复修订及 `image_queued` 或 `image_waiting_receipt`；旧操作已可能派发时，其只读核对不阻塞新意图。修复行指向当前要结算的任务，旧操作仍可按绑定及旧修订独立核对。领取、任务成功或失败的结算都比较修复行的账号、修订、目标及任务 ID，晚到结果不能完成之后的修复。现有 `ClaimCredentialRepair` 只应把 Sub2 工作交给普通修复 worker。现有 `auto_continue=false` 调用映射到 `none`；旧调用的默认值与原 Free 策略维持原意。服务端处理器按本次目标判断对应服务是否可用。[修复数据结构](../../internal/store/credential_repair.go) · [现有处理器](../../cmd/server/credential_repair.go)

| 证据来源 | 账户级清理前的核实 | 失配动作 |
| --- | --- | --- |
| AUTH 当前操作收到的可信个人官方终态 | 核对官方证据、当前主档、规范邮箱、任务来源、正向意图、当前操作与输入修订。比较当时快照和当前普通版本，两者可恰好为 0。 | 停止本项并记录待核实；过期凭据和误归属错误不能删除其他账号。 |
| 目标对已经安装的身份确认官方终态 | 核对可信个人端点、之前已安装的 Web 用户与工作区、观察中的用户、活跃管理版本及目标凭据版本。当前账号修改本地输入不撤销目标永久屏障。主档清理另核对主档归属与普通版本。 | 维持目标封禁并停止该绑定，待确认后才清理主档，缺乏身份归属时保留本地资料。 |

普通 `markOfficialUnavailableTx` 继续要求正的普通成功版本。拟为直登证据增加专门入口，按上表验证后在同一事务写入去重的官方事件并进入 `finalizeOfficialUnavailableTx`。精确的 Sub2 绑定清理仍需其既有依据。普通页面错误、密码资料问题、单个工作区停用都保留各自既有分类。[生图登录终态](../../internal/store/image_login_terminal.go) · [官方证据与清密](../../internal/store/lifecycle_policy.go)

## 开发交接与定向验收

| 代码位置 | 本角色向调用方提供的结果 |
| --- | --- |
| `Open`、`seal/open`、主档写入和租约 | 增量迁移、输入版本、加密、同账号互斥。[主档](../../internal/store/store.go) · [租约](../../internal/store/account_recovery.go) |
| `ApplyImageSupplyAction`、绑定和任务查询 | 拟新增的单行受理与请求键查询、旧动作兼容、精确比较、固定脱敏回执。[现有生图存储](../../internal/store/image_supply.go) |
| `MarkImageTaskSent`、`SettleImageTask`、`ReconcileImageAccount` | 当前与已被替代的回执分流、入池结果和未决记录可恢复、终态和退池有归属。[现有控制入口](../../cmd/server/image_supply.go) |
| `ListImageSupplyAccounts`、`imageSupplyOverview`、`ListFreeAccounts` | 生图全池按绑定计数；普通 Free 覆盖按候选 ID 与已验收绑定取交集，再按来源分项。[生图列表](../../internal/store/image_supply.go) · [普通列表](../../internal/store/free_accounts.go) |
| `PatchAccountCredentials`、`ClaimCredentialRepair`、终态清理 | 修复目标持久化、冲突报错与清密原子性。[资料维护](../../internal/store/credential_repair.go) · [终态](../../internal/store/lifecycle_policy.go) |

以下是实施后的存储测试清单。本次文档撰写仅核对源码。

| 测试组 | 隔离 SQLite 中需要证明的行为 | 可复用的现有用例 |
| --- | --- | --- |
| 迁移与回退 T14、T18 | 旧库与损坏迁移失败副本、两次打开、历史在途任务、回退期间编辑再升级。旧手动／自动任务及回执行的 `breaker_trial` 都是 0，非法值违反约束，迁移后的旧手动回执不能清熔断，过期资料不能重新派发。 | `TestCredentialRepairAddsRecoveryTaskBindingToExistingDatabase`。[修复测试](../../internal/store/credential_repair_test.go) |
| 单号诊断与登录熔断 T12 | 覆盖新批量、自动、关联重放、旧诊断、同毫秒及真正当前诊断。逐项核对创建、领取、写入、成功回执和熔断状态。诊断过程中出现独立管理鉴权或实例故障仍保持暂停。 | `TestImageSupplyLoginBreakerIsIndependentFromManagementPause`。[生图熔断测试](../../internal/store/image_supply_test.go) |
| 输入资料与并发 T03–T06 | 新增、相同值、空列沿用、确实修改、清空、重复清密；同键异内容、不同邮箱同键、同邮箱不同键及普通登录/删除竞态；各路径使用事务屏障观察旧结果未覆盖新值 | `TestRecoveryLeaseExcludesNormalLoginAndDelete`、`TestDeleteAccountByIDConcurrentWork`。[账号恢复](../../internal/store/account_recovery_test.go) · [主档](../../internal/store/store_test.go) |
| 回执与迟到结果 T07、T08、T17 | 检查点前后重启、目标已写但响应丢失、目标永远没有旧记录、已观察到更高版本、查询失败。覆盖旧空结果、已证实 `installed` 后被替代、无证据触发 `superseded_unconfirmed`，以及清密后历史结果仍可查。当前额度只关联 `binding_operation_id`。 | `TestImageSupplyRejectsStaleLoginAndRemoteRevision`、`TestImageSupplySettingsAndActionCAS`。[供应存储](../../internal/store/image_supply_test.go) |
| 原任务阶段与诊断 T06、T07、T17 | 构造旧操作需处理、当前绑定更新以及旧 worker 迟到结算。原操作阶段和诊断保留原归属，新尝试正确清除临时原因；历史空值、未知错误脱敏、取消、替代及重启均可区分。 | 在同一组任务状态与版本测试中分别断言 `task_phase`、`task_reason` 和 `operation_reason`。[供应存储](../../internal/store/image_supply_test.go) |
| 来源与状态 T01、T02、T09、T10、T12、T15 | 零普通历史、个人与其他工作区观察、自动/手动与系统暂停的差别、目标身份及版本失配、同观察去重、两类账号统计交集 | `TestImageSupplyCurrentReauthorization`、`TestImageSupplyOverviewAndQuotaOrder`、`TestImageSupplyAutomaticallyEnrollsFreeObservations`、`TestImageAccountReviewHonorsFinalState`。[供应](../../internal/store/image_supply_test.go) · [自动供应](../../internal/store/image_supply_auto_test.go) · [复核](../../internal/store/image_account_review_test.go) |
| 生命周期与修复 T11、T13 | 浏览器与已安装目标两类证据分别覆盖零版本、当前版本、错误身份和晚回执；双用途账号从不同页保存资料或继续处理，重启只完成一次 | `TestRetireImageLoginAccount`、`TestLifecycleTerminalCredentialConvergence`、`TestCredentialRepairPersistsEditsAndContinuationAtomically`。[登录终态](../../internal/store/image_login_terminal_test.go) · [生命周期](../../internal/store/lifecycle_policy_test.go) · [资料修复](../../internal/store/credential_repair_test.go) |

新增测试按总方案的 `TestImageBatchLogin…`、`TestImageDirect…`、`TestLoginCredentialsRevision…` 命名。使用精确的测试名定向执行，竞态测试用可控阻塞点复现。生产记录、真实资料、访问令牌和外部账号均不属于测试夹具。
