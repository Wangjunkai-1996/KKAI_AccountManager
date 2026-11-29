# KKAI_AUTH 生图账号供应后端开发文档

本文规定 AUTH 的事务、存储、登录和后台执行边界。跨仓字段、错误码、状态枚举、轮询参数和管理接口均以[共享契约](contract.md)为准。实施顺序及授权范围见[评审方案](../free-image-supply-plan-20261129.md)。本文中的表结构和 Go 符号是拟新增实现。

运行时通过 `OPENAI_LOGIN_IMAGE_URL`（回环 `http://127.0.0.1:<port>`）、
`OPENAI_LOGIN_IMAGE_KEY_FILE`（独立管理密钥文件）、
`OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE` 和
`OPENAI_LOGIN_IMAGE_TARGET_INSTANCE` 启用目标连接。四项缺省时供应 worker
保持停用；配置不完整、密钥权限不是 0600 或目标实例不匹配时只读并暂停，
不会尝试登录或向目标写入。AUTH 与目标的管理密钥、摘要密钥和公共图片 Key
必须分开保存，网页凭据仍只进加密任务载荷。

## 源码落点

| 当前入口 | 实施位置与要求 |
|---|---|
| 普通登录、历史重登、付费账号复活、套餐复核 | 在 `(*Store).finishAttemptTx` 的成功分支写入精确的 `login_attempts` 观察后调用 `reconcileImagePlanTx`，与凭据和套餐共用原事务。`FinishAttempt`、`AccountRecoveryLease.FinishAttempt`、`FinishPlanConfirmation` 均通过该入口落库。调用方继续按现有规则结算原任务。[store.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1372) · [account_recovery.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:978) · [plan_confirmations.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/plan_confirmations.go:565) |
| Codex OAuth 刷新 `taskID == 0` | `UpdateOAuthResultByID` 持有账号锁后调用 `AccountRecoveryLease.UpdateOAuthResult(ctx, 0, result)`。在该方法插入 `observation_source='token_refresh'` 并取回版本后，同事务执行套餐协调。即使空套餐保留了 `sub2_policy`，该次套餐观察仍是未知。[store.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:825) · [account_recovery.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1021) |
| Codex OAuth 刷新 `taskID > 0` | 使用上行同一落点，放在 `cancelSub2ForFreeTx` 和 `checkpointRecoveryTx` 的分支前。Free、付费、未知均进入协调。保留现有 Sub2 结算、原凭据版本校验和清理限权。[account_recovery.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1075) |
| 个人终态 | `finalizeTerminalUnavailableTx` 在同一事务调用 `retireImageBindingTx`，取消和清除未交付网页载荷，写入有序的目标撤销意图。覆盖登录完成、检测、已核验的 Sub2 观察和启动期补齐。目标反馈经专用 `MarkImageOfficialUnavailable` 入口验证后调用现有终态事务。[lifecycle_policy.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:348) · [MarkOfficialUnavailable](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:459) · [discarded_history.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/discarded_history.go:12) |
| 清理 AUTH 本地账号记录 | `DeleteAccountByID` 在现有事务内核对账号无活动工作。若已有 AUTH 托管的生图绑定，增加可追踪的目标撤销意图并保留绑定与任务，再删除本地主档。历史清理仍只影响该 AUTH 来源拥有的生图绑定，原 Sub2 历史清理语义保持。界面确认文案需反映此后果。[store.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1510) · [history.go](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:224) |
| Free 列表 | `ListFreeAccounts` 保持现有套餐证据逻辑。同一读快照中用来源 ID 批量关联 `image_supply` 和 `image_actions`，单独显示 AUTH 授权与网页授权。已退出 Free 或只剩墓碑的托管记录可经供应视图查到。绑定视图的每行同时返回当前主档的 `source_version`，主档已移除时返回 `0`。读取只查本地，后端状态接口和动作沿用管理员会话。[free_accounts.go](/Users/tokk/Desktop/KKAI_AUTH/internal/store/free_accounts.go:91) · [plan_confirmations.go](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/plan_confirmations.go:302) |

`reconcileImagePlanTx` 根据同一账号当前成功版本和此前最近的**可信明确套餐**观察作判断，信任 `oauth_login` 和 `token_refresh` 来源。查询先定位当前成功版本，再取版本之前有明确套餐的最近观察。只有付费前态和本期明确 Free 达到自动接入资格。历史展示用 `accounts.plan_type`、`sub2_policy`、legacy hint 和依赖 `isR1PaidPlan` 的来源标签不参与资格判定。自动供应覆盖 `IsSub2PaidPlan` 支持的付费品类，现有 Sub2 清理仍按原证据规则。当前 Codex AT 自然过期只改变 AUTH 授权显示。 [套餐视图](/Users/tokk/Desktop/KKAI_AUTH/internal/store/free_accounts.go:91) · [套餐集合](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:124)

同一段 Free 观察中的后续普通登录或刷新只推进事实版本。已有任务在新事实仍支持同一账号与同一接入意图时可在事务内更新其依据。新的明确 Paid 或未知观察即刻登记当前绑定的退出或停调意图，并清空过时的待交付网页凭据。已因套餐未知被系统停调的绑定在新的可信观察确认 Free 后，自动开关开启时创建一次新的网页 OAuth 并进行生图验收。人工暂停或移除仍由管理员明确解除。临时网络故障和普通登录错误沿用当前生图状态。网页 Paid、未知或工作区冲突登记一次可追踪的套餐复核请求。持续的同一网页冲突在复核后留在待处理，由管理员接手。恢复调度需要目标网页侧重新确认同一用户及明确个人 Free。 [当前复核落库](/Users/tokk/Desktop/KKAI_AUTH/internal/store/plan_confirmations.go:565)

网页证据触发套餐复核时，复用现有套餐复核的执行机制。先在 `image_tasks` 保存观察与复核意图，再由内部入口接受已核实的绑定、观察 ID 和最新 AUTH 版本。现有批次表的 `trigger` 约束只允许 `manual` 和 `workspace`。为避免重建旧表，内部入口采用现有 `manual` 值及保留 `image-` 请求键前缀，公共提交拒绝该前缀。内部创建、领取、进入浏览器前的资格检查都按保留前缀识别为生图自动复核，应用生图开关与绑定门禁。复用共同 Codex 套餐落库，只关联生图绑定，禁止借用工作区分支的 Sub2 续接授权。与同版在途复核重叠时引用原工作项，与旧版重叠时保留等待资格。回退到不认识该前缀的 AUTH 版本前，先核对并结算或停止这些批次，防止旧 worker 将它们当作普通手工批次继续领取。 [旧表约束](/Users/tokk/Desktop/KKAI_AUTH/internal/store/plan_confirmations.go:83) · [现有套餐复核写入](/Users/tokk/Desktop/KKAI_AUTH/internal/store/plan_confirmations.go:188) · [领取条件](/Users/tokk/Desktop/KKAI_AUTH/internal/store/plan_confirmations.go:435)

## SQLite 和启动顺序

在 `internal/store/image_supply.go` 新增下列两表。时间字段按仓库任务惯例保存 UTC Unix 毫秒。按共享契约约束跨仓枚举与标识长度。

| 表 | 列和约束 |
|---|---|
| `image_bindings` | `id INTEGER PRIMARY KEY AUTOINCREMENT`、`source_instance TEXT NOT NULL`、`auth_account_id INTEGER NOT NULL CHECK(auth_account_id>0)`、`target_instance TEXT NOT NULL`，三者组合唯一。记录 `source_auth_version INTEGER`、`control_revision INTEGER`、`managed_revision INTEGER`、`accepted_revision INTEGER`、`active_revision INTEGER`、`observed_credential_revision INTEGER`，版本均非负。补充 `desired_state`、`observed_state`、`intent_reason`、`permanent`、`observed_terminal_blocked`、`web_user_id`、`personal_workspace_id`、最近观测摘要与时间、最近处理的观察标识、`created_at` 和 `updated_at`。`permanent` 保存 AUTH 认可的永久撤销意图，`observed_terminal_blocked` 保存目标屏障状态，两者约束为 `0/1`。最近观测摘要只含契约白名单元数据。主档 ID 保持普通整数，允许主档删除后执行撤销和对账。 |
| `image_tasks` | 公共列为 `id INTEGER PRIMARY KEY AUTOINCREMENT`、`binding_id REFERENCES image_bindings(id) ON DELETE RESTRICT`、`row_kind`、`receipt`、起止时间。执行行记录 `operation_id TEXT`、`kind`、`state`、`phase`、`managed_revision INTEGER`、`source_auth_version INTEGER`、`observed_credential_revision INTEGER`、`source_observation_id`、`claim_generation INTEGER NOT NULL DEFAULT 0`、`attempt_count INTEGER NOT NULL DEFAULT 0`、`next_retry_at`、`payload_cipher BLOB`、`error_code`。管理员回执行记录 `request_key`、`request_hash` 和 `effective_task_id REFERENCES image_tasks(id) ON DELETE RESTRICT`。以 `CHECK` 区分两类必填字段。`payload_cipher` 仅在需要继续交付已取得凭据时存在。请求回执和历史只存白名单字段。 |

- 对 `image_tasks(binding_id)` 加覆盖有效执行状态的部分唯一索引。检查与索引谓词使用同一组内部状态。收到更高优先级的移除或停调时，先取消旧任务并清空载荷，再创建新任务，整个过程使用原事务。暂停或移除需求可抢占已领取任务。旧执行线程只能发现领取失效后退出。
- `image_tasks(state,next_retry_at,id)` 支持领取查询。执行行以 `UNIQUE(operation_id)` 和 `UNIQUE(binding_id,managed_revision,kind)` 约束身份。自动恢复另设以绑定、失效时的生效管理版本、失效凭据版本为键的持久唯一约束。该生效版本用独立列保存，因为任务的 `managed_revision` 是新命令版本。`source_observation_id` 仅用于追溯。管理员回执行对 `request_key` 建独立部分唯一索引并保存规范请求摘要。认证和输入格式校验通过后，事务先查原键及其摘要，再检查当前主档、版本、开关与操作资格。键和摘要一致时返回原操作回执，异参按契约报冲突。`retry` 继续已有交付时复用执行行，仅追加该按钮自己的回执行，既有请求键、操作 ID 和请求载荷都能在重启后找回。
- 管理意图和目标确认状态分列。`control_revision` 实现管理页面的 `expected_revision`，仅当操作资格或意图改变才增长。`managed_revision` 由 AUTH 分配给跨仓命令。目标的 `accepted_revision` 表示持久接收，`active_revision` 表示生效。`credential_revision` 由目标在同一绑定生命周期内单调递增，每次实际安装新 Token 或日常刷新成功都推进，暂停和移除保留最后值。比较观察时核对其管理版本和凭据版本与对应活动或待验收记录。创建绑定时冻结来源实例及目标实例。配置变化或响应实例不匹配时暂停并核对原绑定。
- 全局开关及熔断档案使用现有 `store_meta` 保留命名空间，通过 Store helper 的 `seal/open` 处理 `value_cipher`。配置包含用户选择及变更时间。熔断只保留固定原因、来源、观测窗口、打开时间和受控试探状态。两者可在事务内同任务比较，浏览器或进程重启不清除选择。

`Store.Open` 在现有 `migratePlanConfirmations` 之后增加 `migrateImageSupply`，先于 `convergeTerminalCredentials` 和 `convergeDiscardedAttempts`。迁移仅创建表、索引和默认关闭的设置，支持旧库和重复运行。完成现有 `RecoverInterrupted`、`RecoverAccountRecoveryTasks` 和 `RecoverPlanConfirmations` 后运行 `RecoverImageTasks`，再创建 worker。后台初始化或配置错误需按共享契约反映状态。现有数据库单连接，事务内的查询全部传同一 `tx`，网络和浏览器调用在事务外。 [Store.Open](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:163) · [store_meta](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:394)

## 意图登记、执行和恢复

1. `enqueueImageTaskTx` 从主档、绑定、持久设置和观察选出动作。精确比较账号、来源实例、目标实例、管理版本及人工意图后分配新版本和操作 ID。重复证据返回已有回执。旧任务替换和待交付密文清理与新动作同事务。Free 事务只登记或调整应有任务。存量迁入须由管理员在查看候选后提交显式 `backfill` 操作，并使用同一入口按实时证据逐号受理。自动开关打开后继续新观察触发的工作和已受理任务。修改开关、启动、GET 和重启恢复均不为历史快照补建任务。
2. `ClaimImageTask` 从到期工作中按撤销优先、到期时间和 ID 领取。一个短事务检查设置、熔断、人工状态、最新套餐、终态与源版本，比较并更新待执行行，推进 `claim_generation` 后读取工作。设置关闭时，自动 OAuth 与自动 `active` 写入保持暂停。管理员显式操作、状态读取和保护性的停调与撤销继续执行。远程状态读取只核对本地记录且不以失联推断 401。
3. 仅需要新 OAuth 时获取 `AcquireAccountRecovery`，随后进入 `acquireRecoveryLoginSlot`。等待锁或登录槽失败可重新领取，不计上游尝试。准备浏览器前再短事务校验工作并记入登录阶段。领取标记与真正开始登录分开记录。使用有界执行上下文与 `login.WithSingleAttempt`。账号锁持有到结果持久化，登录槽在浏览器结束后及时释放。REST 管理操作不占登录槽。[账号锁](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:928) · [共享登录槽](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1095)
4. `SaveImageLoginResult` 使用独立的短持久化上下文提交结果，比较 `id`、原阶段、`claim_generation`、原操作 ID、绑定管理版本和当前资格。身份或来源变化时放弃迟到结果并清理任务密文。成功时在同一事务保存加密网页载荷和下一阶段。身份、用户交互和管道错误仅写固定的原因。CAS 失败不会覆盖更新后的绑定。
5. `ApplyImageTask` 发送前重新比较绑定和目标实例，检查当前开关及熔断，通过后才解密当前任务所需载荷。自动任务只在开关开启时发送或重发 `active` 命令。携带已保存的操作 ID 和管理版本。以 GET 返回的同实例、来源、`operation_id`、`accepted_revision`、`active_revision` 及契约状态联合结算。完成标记和载荷清理同事务。响应丢失或客户端超时后，先查询目标回执。开关关闭期间仅继续读回可能已发送的自动 `active`，能证明已生效时照常结算，本地保留尚未确认任务的原操作标识和载荷。恢复开启时，只有目标能证明没有接收该操作且本地意图仍有效，才重发同一请求。不得换操作 ID 或重新网页登录覆盖可能已被目标刷新的 RT。目标已验收拒绝且清除待验收凭据时，结算为需处理并清除 AUTH 密文。人工纠正后需要新凭据才能再次验收时，另建高版本授权任务。
6. `RecoverImageTasks` 区分未发出登录、浏览器中断、已保存载荷、交付不明和终态撤销待回执。前两类在资格仍在时按退避进入下一轮，新的浏览器轮次重新生成 PKCE 和 state。旧轮授权码无法可靠复用。已有密文续交付，已提交或可能提交的操作先查回执，终态撤销凭持久意图补齐。恢复不把所有执行中任务直接改成待登录。

`imageSupplyService` 放在 `cmd/server/image_supply.go`。一个登录 worker 串行执行浏览器工作，一个轻量控制 worker 处理短时管理写入及对账，优先领取保护性暂停和移除。二者复用同一任务表、持久阶段和唤醒信号。登录 worker 独占网页 OAuth 阶段及共享登录槽。控制 worker 无需等待浏览器或获取该槽即可处理保护性 PUT。两者以任务版本和领取代数保存结果。短暂网络竞态中已发出的旧写入可能完成，目标按版本拒绝过时写入或先短暂接受旧操作，保护性高版本接收和读回负责收敛。先初始化 Store 和共享登录 service，再启动两类工作。退出时先取消并等待工作完成，再关闭 Store。`runServer` 按契约注册设置、绑定查询和操作路由。管理员动作借用现有管理员 wrapper、同源及严格 JSON 请求验证模式。前端路由读取 Store。 [runServer](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/main.go:145) · [现有严格 JSON](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/plan_confirmations.go:338)

目标可能在交付被 AUTH 读回前就已经运行并报告 401。此时按共享契约准确核对已应用交付与失效证据，先在同一事务结算旧任务及清密，再登记恢复任务，避免唯一有效任务约束使账号一直停留在待验收。

同一阶段按现有 `recoveryRetryDelay` 的可重试错误策略退避，尊重 `Retry-After` 和共享契约预算。管理密钥、OAuth client 或统一出口异常经状态聚合进入熔断，暂停新自动登录。恢复时仅允许一个受控试探，状态回执确认后解除。熔断和开关不覆盖人工暂停。已经开始的登录可在版本与资格仍成立时落盘为待交付，自动任务等开关开启后再发送 `active`。 [现有退避](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1245) · [复核自动开关检查方式](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/plan_confirmations.go:149)

## 网页 OAuth 和秘密边界

新增固定 profile 的内部入口 `LoginWebImageWithProxiesContext`，保持现有 `LoginWithProxiesContext` 绑定 Codex profile。`loginAttempt` 共用浏览器上下文、邮箱密码、TOTP、工作区选择、代理链、超时和错误分类。参数选择仅在固定 enum 间分支，调用方无法指定授权网址、回调或 token URL。通过类型区分网页结果与 Codex `LoginResult`，防止误传 `FinishAttempt`。目标资料验证和网页用户 ID 读取以阶段 0 验收过的服务端接口为准。 [AUTH 登录服务](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:526) · [代理入口](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:1094)

Codex 继续使用其本地回调和表单交换。网页 profile 参照目标 `build_authorize_url` 与 `exchange_code` 固定请求格式、client、audience、scope、用户代理和回调地址。每轮有独立随机 PKCE、state，若使用 ID Token 验证身份还需 nonce 与签名、issuer、audience、有效期。捕获回调时解析并校验精确 scheme、host/port、path，拒绝 userinfo、fragment、重复或缺失 state/code、冲突参数。错误回调也先校验 state。交换只向固定 HTTPS 端点，并限制响应体、禁止不可信重定向。现有 OAuth 响应分析可供分类参考，未验签的 JWT 展示字段和浏览器错误自由文本不能提供终态证据。 [AUTH 授权与回调捕获](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:660) · [Codex 交换](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:1174) · [现有 state 校验](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:1764) · [网页授权与交换](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/oauth_login.py:34)

网页登录只读取 `GetCredentialsByID` 给浏览器执行使用，沿用现有出口选择和有限预检策略。既有 `accountLoginProxy` 同时包含 Sub2 绑定和默认出口查询，复用时只提取共同的保存出口验证、明确直连和受限回退部分。生图供应不得以 Sub2 绑定存在或可访问作为先决条件。任何身份无法核对、密码/TOTP 不匹配、必须邮箱或手机交互的结果保留为需处理。使用目标核验的可信身份和稳定网页用户 ID，邮箱辅助首次匹配与后续核验，工作区 ID 单独验收。 [资料读取](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:789) · [现有出口选择](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery_egress.go:157) · [Codex 主体验证](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:405)

管理客户端采用明确目标实例和固定地址、有限超时、不跟随重定向。密钥来自部署配置，仅作为私有请求认证头。网页授权码、回调、浏览器正文、密码、TOTP、OAuth 密文及管理密钥不出现在 API 输出、日志、命令行参数和诊断记录。`GetOAuthResultByID`、现有 `accounts` 凭据和 `login_attempts` 只服务 Codex。网页 Token 成功交付后清除本地待交付密文，目标侧负责日常刷新。 [现有存储加密](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:561) · [现有 OAuth 存储](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:795)

## 终态和人工意图

`MarkImageOfficialUnavailable` 在短事务校验受信端点、来源及目标实例、`auth_account_id`、目标生效的 `active_revision` 和 `credential_revision`、已核验网页主体及允许的个人终态码。有效终态观察可以在断线后补报，证据是否仍有效由最新绑定和身份比较决定。目标 `terminal_blocked` 独立于上一条命令的 `permanent`。排空期间高版本 `accepted_revision` 可能领先，终态判定仍以实际活动版本为依据。确认个人终态后取消待验收授权，发出高于本地管理版本及目标已接收版本的永久移除命令。AUTH 最新身份或来源版本已变化时先复核。`accountstate.OfficialStatus` 按明确码分类，工作区异常进入套餐复核。生命周期事件、待处理任务取消、目标撤销意图、主档密码/TOTP/代理/Codex Token 清理和未交付网页 Token 清理在同一本地事务完成。这个入口只授权生图移除，旧 Sub2 远端删除仍须满足原冻结绑定和清理证据。重复终态复用已有撤销版本，目标离线时保留撤销并继续对账。 [错误分类](/Users/tokk/Desktop/KKAI_AUTH/internal/accountstate/official.go:5) · [终态事务](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:348)

现有其它渠道已有的 `discarded` 规则保持其原语义。该状态退出生图供应并记录真实来源，网页 OAuth 的密码或验证失败不会进入该规则。人工移除生图只登记该绑定的撤销和意图，仍保留 AUTH 资料。信任版本、身份和墓碑必须随恢复对账核验。双方证据均回退且无法证明最终版本时，保持托管停调并交人工核对。历史回填和临时故障恢复不得擅自清除人工移除或暂停。

## 定向验证

以下命令在 `KKAI_AUTH` 根目录执行，拟新增测试完成后才有对应测试名。全套和真实单号场景依照评审方案的实施授权与测试规则。所有本地 fixture 使用临时数据库、临时 key、合成凭据和 `httptest` 假目标。

| 命令 | 验收对象 |
|---|---|
| `go test ./internal/store -run 'Test(ImageSupply|FreeAccount|Lifecycle)' -count=1` | 老库增量迁移、重复开启、普通/复核/恢复成功原子登记，`taskID=0` 和 `taskID>0` 刷新路径，付费名单及 Free 历史证明，Paid/未知停调，重复观察去重，终态/物理删除同事务、过期工作和密文清除。 |
| `go test ./internal/login -run 'Test(WebImageOAuth|OAuthCallback|ParseOAuthIdentity)' -count=1` | 两固定 profile 请求快照、精确回调/重复参数/state 拒绝、普通浏览器错误分类、网页结果无法进入 Codex 凭据路径。用本地假端点或授权 URL fixture。 |
| `go test ./cmd/server -run 'Test(ImageSupply|PlanConfirmationWorker|WorkspaceAvailabilityExisting401RecoveryArchivesFree)' -count=1` | 同号互斥、共享登录槽、去重、读回补偿、临时重试、未知响应重启、已保存的网页载荷续投、开关/熔断与人工暂停、错实例/旧版本/终态不误授和网页失败不触发 discarded。 |
| `go test -race ./internal/store ./cmd/server -run 'TestImageSupply(Concurrent|TerminalRace|DeliveryCAS)' -count=1` | 只覆盖特定并发和终态相撞场景。实施者依据冷、热编译预计耗时适用全套和长命令审批要求。 |

至少一个崩溃测试应重新打开真实临时 SQLite 文件并驱动新的 service 实例，确认回执和 `payload_cipher` 检查穿过实际恢复入口。纯 in-memory mock 无法验证落盘边界。官方终态、丢回执、工作区冲突、HTTP 401 和验证码错误通过合成证据验证。真实单号单独记录账号身份、网页套餐、额度、出图和刷新结果，报告只保留脱敏结论。
