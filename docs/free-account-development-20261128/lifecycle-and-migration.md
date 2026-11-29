# 账号生命周期、Free 查询与存量纠正

适用于 AUTH 的存储、登录、检测和 Sub2 恢复开发。本文以 2026-11-28 的工作区为源码基线。下文的隔离状态、证据字段、事务和迁移步骤均为拟实现设计。实施时使用临时数据库和测试替身验证。产品判定以已批准方案为准。[实施方案](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-implementation-plan-20261128.md)

## 1. 套餐证据与归档查询

每个 AUTH 账号返回一行。读同一个 SQLite 快照，用同一时刻的 UTC 秒计算分页、分类和计数。先聚合登录历史，再关联账号、阻断证据和本地复核状态。API 按页返回元数据。凭据存在性可以读取密文字段长度，列表查询无需解密。登录与检测的时间字段分别使用秒、毫秒，版本比较以成功 attempt ID 为准。[账号及历史表](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:313) · [凭据存否查询](/Users/tokk/Desktop/KKAI_AUTH/internal/store/credential_fields.go:20)

| 查询步骤 | 拟实现规则 |
|---|---|
| 当前版本 | 从该账号**全部**成功 attempt 中按 ID 取最新一条，包括空套餐、历史迁移来源。随后判断这条记录是否由 `oauth_login` 或 `token_refresh` 明确报告 `free`。当前成功源不可信或套餐缺失时，当前确认套餐为空。|
| 最近套餐 | 按 ID 回看可信成功记录。取最近明确、已识别的套餐以及对应时间。未知别名、空值和同次声明冲突可展示待核原因。最近可信套餐为 Free 才保留 Free 列表成员资格。最近可信结果为付费时退出。其后即使出现空套餐，也不能重新进入 Free 列表。仅 `legacy_oauth_login` 或账号行的显示值只作候选依据。|
| Free 来源 | 定位最近一段连续明确 Free 观察的起点，空套餐不截断该段。起点前紧邻的明确套餐为 Plus、Team 或 R1 Business 别名时显示相应来源。确有完整本地历史、第一条成功授权即明确 Free 时显示“首次观察为 Free”。中间出现 Pro 等其他套餐、此前来源不清或只有旧快照时标“历史来源未知”。重复 Free 刷新可更新最后确认时间。|
| 终态与阻断 | 优先排除真实个人账号终态、本地废弃或仍锁定的旧记录。剩余账号用当前版本检查已确认的撤销、工作区异常、身份冲突等证据。以原始失败的**目标成功版本**关联，核对结果时间。邻接的失败 attempt ID、最近一条文案和 `accounts.status='failed'` 单独不足以阻断。新成功版本使旧版本的阻断失效。普通网络/代理故障、429 只更新最近复核结果。|
| 可用 | 本版明确 Free、有完整 AT/RT 密文、本版访问令牌到期时间已知且晚于当前时刻，且没有有效阻断。到期时间恰好等于当前时刻即进入“需要重新确认”。显式工作区异常、当前授权已撤销、凭据不完整或到期不明均退出可用计数。只有登录资料缺失且需要重新登录时显示“需补资料”。|
| 页面状态 | 先算档案成员资格和可用条件，再关联复核任务。活动任务作为操作状态叠加，保留最近确认时间。再次授权成功后依新版本重算。区分“当前成功套餐待确认”“历史最后一次确认 Free”和“复核正在执行”。|

可复用当前版本的可信来源条件和付费别名判断。SQL 可用窗口函数或分组后回连 ID，同一次查询取得当前行、最近明确观察和 Free 起点的前序行。以查询计划和临时夹具评估账号历史复合索引，避免页面每行再次调用仓储方法。[版本来源](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1128) · [付费别名](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:124) · [旧来源回填](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:466)

**到期证据需要跟随本次 AT。** 当前登录解析可回退到 ID token 的到期时间，刷新缺失到期时间时保留账号行的旧值。拟为成功 attempt 保存可空的本版 AT 到期秒数，由本次可信授权结果的 AT `exp` 或本次交换返回的正 `expires_in` 计算。两者均无则保存空。账号行可继续供原调用方展示。存量若能严格证明当前账号行的时间属于最新成功 OAuth 的同版 AT，可回填。要求当前成功 attempt、账号、最近成功时间一致，能确认时间来自 AT 或本轮有效期。只证明 attempt 匹配却无法排除 ID token 回退，也应留空。旧刷新继承的时间不回填。缺少这层证据时保留最近确认 Free，显示“需要重新确认”，下一次正常授权取得新的到期证据。[同次登录处理](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:767) · [到期回退](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:1498) · [刷新更新](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1066)

拟新增 `login_attempts.access_token_expires_at INTEGER NULL DEFAULT NULL`，单位为 UTC Unix 秒，非空值须大于零。它随原 attempt 的外键生命周期保存。上游解析至仓储的 `login.LoginResult`、`store.Result` 和恢复结果适配器统一传拟新增的 `AccessTokenExpiresAt *int64`。授权交换完成时取同次 AT 的正 `exp`，缺失则取交换收到时间加本轮有效的正 `expires_in`，均无则传 nil。必须在 ID token 到期回退之前单独取值，保留既有 `ExpiresAt` 面向原调用方的含义。刷新入口只传本次结果里属于新 AT 的有效期。所有成功写入入口把这个独立值和本版 attempt 原子保存，失败 attempt 保持 NULL。列表只读取此字段。原表的 `expires_at` 和 `last_success_at` 相同不足以确认本版 AT 过期时间。

## 2. 事件分类和接入点

在 `internal/accountstate` 提供共享的账号级与工作区级分类，保留原始机器码和来源。优先级依次为可信的个人账号删除／禁用或官方明确删停页面、独立的本地废弃、精确工作区三码、已有凭据失效分类、普通失败。明确个人终态和 401 同时出现时执行终态。只有 HTTP 402、权限不足、额度耗尽或任意账单文案时使用原失败分类。代理或管理接口自身的错误不能冒充账号上游响应。[当前官方映射](/Users/tokk/Desktop/KKAI_AUTH/internal/accountstate/official.go:7) · [精确删停页面](/Users/tokk/Desktop/KKAI_AUTH/internal/login/errors.go:375) · [本地废弃规则](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:104)

| 入口 | 拟实现接入 |
|---|---|
| 初登、手动重登、复核 OAuth | 错误写入时单独处理 `payment_required`、`subscription_expired`、`deactivated_workspace`，保存版本和来源，退出个人账号终态分支。当前登录若已经是同一异常的套餐复核，以本任务需处理结果结束。原初登 Free 最多额外重试三次只针对新建账号，复核任务不取得“新账号”资格。[登录错误落库](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1398) · [首登预算](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:454) |
| AUTH 检测 HTTP 与 SSE | 保留原始码并区分工作区异常。只在检测已提交为 finished、确实发起上游请求、账号/凭据版本仍匹配时产生事件。先综合 HTTP 与流内证据判个人终态，再判工作区，然后走当前 401、令牌过期等分类。工作区事件提交给本地套餐复核，保留账号密文。[探测分类](/Users/tokk/Desktop/KKAI_AUTH/internal/probe/client.go:301) · [版本防护](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_checks.go:594) · [检测动作](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_checks.go:129) |
| Sub2 写回后验证、延迟复检 | 解析结构化错误和已支持的包装格式时保留三码。在账号 lease 内核对当前任务、操作、远端身份和凭据版本，接入同一事件事务。暂停原绑定并结束当前失败的写回或复检步骤。真实账号终态继续走 `MarkOfficialUnavailable`。普通 401 继续使用原有恢复开关、有效检查和重登断点。[Sub2 分类](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery_verify.go:253) · [写回后验证](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:783) · [延迟复检](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recheck.go:128) |
| 现有 401 自动恢复 | 继续由现有开关、候选检查、绑定门禁、按账号锁控制。有成功断点时复用已有凭据，新任务进入 `loginAgain`。成功 Free 走原保存事务并结束付费写回。成功付费按原授权验证恢复。401 本身不再额外创建套餐复核任务。[自动入队](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_monitor.go:394) · [已有分流](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:643) |
| 成功授权和可信刷新 | 登录保存同次套餐、来源、工作区和凭据。令牌身份冲突归失败，同次套餐冲突归未知。保留现有同 issuer 的稳定主体比较，允许同一用户换到个人工作区。刷新报告明确 Free 可用于本地归档。现有刷新事务没有冻结原绑定的 request key，只允许已有规则授权的远端退池。[登录保存](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1382) · [刷新保存](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1075) · [主体校验](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:403) · [套餐冲突](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:1479) |

## 3. 工作区隔离与本地复核的事务

### 持久记录

下表为本模块拟新增的 SQLite 列。除表中另有说明，各列均允许 NULL、默认 NULL，旧 fixture 和旧数据库记录以 NULL 读取。`account_lifecycle_events` 现有账号 ID 设计为审计快照，账号硬删除仍能按原标识追溯记录。下列跨业务表的 ID 和版本同样保存事件发生时的原值，**不建指向可删除业务行的外键**。每次申请可执行权限时必须重新核验对应实体、身份与版本。事件自引用及队列指向原事件的引用采用限制删除，不级联擦除事件。[现有事件结构](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:354)

| 新列 | 类型与数据来源 |
|---|---|
| `account_lifecycle_events.source_credential_version` | INTEGER。请求开始时该账号的成功 attempt ID，受保护的零值表示经过同事务核查、此前没有成功记录。NULL 表示原始版本无法证明。|
| `workspace_id` | TEXT。上游失败指向的工作区 ID，或确能回链的原凭据工作区。缺失时用 NULL，只显示本地候选，不能用邮件或最近一次个人工作区填充。|
| `parent_event_id` | INTEGER，自引用 `account_lifecycle_events(id) ON DELETE RESTRICT`。工作区首事件为 NULL，同一异常的其他来源/后续事件指向首行。来源为纠正记录时指向那一个被纠正的原始或派生事件。现有 `source` 区分这两种关联。|
| `destination_key, operation_id` | TEXT。只取触发时可信绑定的目的地和 operation。|
| `binding_id, remote_id, binding_version` | INTEGER。取同一 `sub2_imports` 行的 ID、`sub2_account_id` 和 `credential_version`。连同上一行两个字段作为一组，全有或全空。旧绑定后续移除时保留原值。|
| `source_recovery_task_id, recovery_source_version, recovery_result_version` | INTEGER。仅在该恢复任务原本有本次原绑定的恢复授权时，取任务 ID、source 版本及当时的 result 版本。已核实无 result 时写 0。|
| `recovery_stage` | TEXT。记录有权原任务进入等待前的实际状态或失败阶段。|
| `original_schedulable` | INTEGER，0/1，取原任务的调度意图。NULL 或 0 均不授权重新启用。|
| `remote_marker` | TEXT，规范 JSON。只留已有 `kkai_auth_recovery` 中的整数 `task_id, credential_attempt_id`。经核实没有 marker 时存 JSON `{}`，没有读取依据时为 SQL NULL。|
| `remote_updated_at` | TEXT。冻结上游详情的 `updated_at`，解析为 UTC RFC3339Nano 再比较版本。|
| `pause_receipt` | TEXT，规范 JSON。对已证实由该任务暂停的工作区，只存整数 `task_id, remote_id`、布尔 `schedulable=false` 及 UTC RFC3339Nano `updated_at`。若需新发暂停，先持久化挂起意图，在核实回执后以原事件 ID、绑定版本和空回执为条件补记一次。结果模糊或有人工改动时保持 NULL，待人工核对。凭据与原响应正文不进这些 JSON。|
| `account_recovery_tasks.workspace_event_id` | INTEGER，引用 `account_lifecycle_events(id) ON DELETE RESTRICT`。专用续接指向已确认的工作区首行，普通任务为 NULL。已有 intent 的恢复任务挂起时登记，续接时复验同一引用。|

上表从 `workspace_id` 至 `pause_receipt` 均属于 `account_lifecycle_events`。没有可续接原任务时，`source_recovery_task_id` 至 `pause_receipt` 的恢复授权快照全部留 NULL，仅保存已能定位的绑定。已绑定的新异常仍可执行一次只停调操作并记录独立结果事件，不会由此产生付费续接权限。

拟使用现有 `source` 枚举扩展。工作区观察统一记为 `workspace_issue`，保留真实机器码，`dedupe_key` 标明来源和原请求，例如 `workspace:check:<id>`、`workspace:login:<attempt>`、`workspace:sub2:<task>:<source_version>:<phase>:<recheck_id>`。Sub2 写回后首次验证以原任务 ID 和已保存的成功版本定位，recheck_id 取 0。延迟复检使用实际已持久化的 recheck ID。重复同一阶段时事务重试复用同一键。首行取当前账号、已知源版本和工作区。在这三个字段上建只覆盖 `source='workspace_issue' AND parent_event_id IS NULL` 且版本及工作区已知的部分唯一索引。在同一事务定位/新建首行，再保存其他原始来源的从行。带原事件的复核再次失败时沿用首行，即便结果版本已经改变。未知工作区/版本时仅依原请求键去重，等待人工核实。自动项引用 `plan_confirmation_items.workspace_event_id` 指向首行。同一个手工项若已经受理同账号同源版本，关联结果时不能扩张其原授权。[队列持久化设计](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-development-20261128/queue-and-api.md)

纠正记录拟使用 `source='workspace_correction'`、`status='corrected'`，每个被撤销的原事件及衍生授权各追加一条，唯一键为 `workspace-correction:v1:<old_event_id>`，用 `parent_event_id` 精确回链。审计、启动回放和删除权限核验以这个关联查撤销结果。对历史工作区误判另外建立可供本地复核的工作区首事件，dedupe key 带原事件 ID，迁移回执记录其来源和新 ID。

1. **提交证据。** 在失败结果同一事务内记录原始事件。将上表的源凭据版本、工作区、原事件及绑定快照写入持久事件，关联登录 attempt、AUTH check 或 Sub2 绑定/任务的唯一请求。当前代码在请求结束后会删除临时冻结行，持久证据必须在删除前取得。缺少可靠工作区/绑定时，只能安排本地核实。普通登录失败若涉及稳定主体冲突，也记录发起时已存在的成功版本，供归档读侧识别。[冻结规则](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:306) · [请求结束](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1444)
2. **阻断旧版本。** 当前版本确认工作区异常时拟设 `sub2_policy=unknown`，有存量 Free 保护时保留 `free_local`。账号行保留密码/TOTP、AT/RT 与最近成功套餐。针对冻结版本取消或挂起待交付、恢复与复检，已发送而结果不明的步骤记待核。各 worker 在远端写入前查当前版本、策略和有效事件，并检查原绑定。运行中的迟到响应只能记历史。真实后续终态可终止复核并清除秘密。调用 Sub2 暂停前确认精确绑定、远端归属和调度状态，仅暂停本次异常所指原绑定，保存暂停来源与结果。对读取失败的保留待核，不授予删除。原人工停调始终保留。
3. **去重及提交资格。** 自动批次键由首事件 ID 派生。自动恢复关闭时保存尚未受理的符合条件事件。已经受理的自动项在 queued 或 retry_wait 暂停领取，保留原批次和原项。已发出的 OAuth 按真实 attempt 结算。重新开启后先恢复原项，再处理尚未受理且仍然有效的事件。若投递晚于事务提交，worker 由持久未受理事件恢复。手工批次继续独立领取。手工及自动的后台套餐复核遇临时网络、429 或代理超时时均按同一退避规则保留 retry_wait、重试次数与下次时间。身份冲突、需补资料及复核后仍遇同一工作区异常进入 requires_action。源版本为经确认的 0 时，仅在领取时仍无新成功记录的情况下运行。
4. **领取和写回。** 复用现有账号 lease、登录槽和数据库版本校验。已取得 lease 的调用方不能再获取同一账号锁。在同一事务比较源版本、创建 attempt 并关联具体任务，结果提交前再次核对。重登资格取决于非终态、可用的本地登录资料及本次复核授权。现有付费恢复队列会拒绝 `unknown` 及无绑定账号。交给套餐复核队列处理。重复事件、账户正忙或源版本改变时返回受理结果或过期结果。工作区选择中断或身份冲突均进待处理。[共享 lease](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:928) · [已有付费恢复门禁](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:301)
5. **处理成功结果。** 普通复核调用本地保存分支。新 Free 写入原账号，取消付费任务。仅当有冻结的原可信绑定、最近明确 R1 付费观察、正确账号和工作区时，由原退池清理授权先停调再删除。新付费只允许原先拥有恢复授权、原绑定一致、人工停调意图已核对的原任务用本次成功 attempt 继续。普通手工复核或自动异常事件本身不产生建号、写回或启用许可。新套餐未知继续保留阻断。当前源码在 `autoDeliver=false` 时走本地 `FinishAttempt`，该事务仍可凭 Free 证据派生退池清理。[本地保存分支](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:552) · [R1 退池条件](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:191)

### 已有恢复任务如何复用本次付费结果

拟在工作区事件关联记录中保存**原恢复任务 ID、冻结时的有效凭据版本**（原任务已有 result 时取 result，否则取 source）、原绑定元组、原调度意图、暂停回执及远端旧 marker/版本。只有工作区错误实际出自这个仍有写回授权的原任务，并能在入库时证明绑定和暂停归属，才登记可续接关系。原任务以现有 `unknown` 状态挂起，错误码拟用 `workspace_review_pending`，清除自动重试动作与时间。已完成、已取消、远端写入结果不明、原交付只允许旧凭据版本、或仅因管理员发起手工本地复核的任务，均不取得续接关系。原任务缺失时，新的付费观察只更新本地。

1. 复核成功事务先核对本地复核 item 的源版本、实际成功 attempt ID、最新成功版本和本版付费来源。用同一事务的条件更新核对原任务 ID、账号、待核状态、冻结 source/result、目标绑定、没有新任务取代，账号当前策略已因新成功变成 `eligible`，再把**原任务**的结果版本指向本次成功 attempt、标记本次事件、设置 `state=queued, retry_action=resume`。保留原检查、目的地和 `original_schedulable`。条件失败时可单独结算本地付费成功并显示未续接，禁止重新取得 OAuth 或新建导入。[原有检查点的更新条件](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1094) · [来源与结果版本比较](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1146)
2. 原 worker 领取后在 lease 内先查关联的事件、任务、成功 attempt 和冻结绑定。当前 `validateRecoveryCheck` 对已有 result 会直接返回，拟在这一分支**之前**验证专属关联。旧 401 来源检查仍按既有规则处理。随后复用已保存的本版凭据。当前 `verifyRecoveryRetry` 将某些远端 marker 与本次 result 比较，拟对明示续接核实**冻结时的旧** marker、原/现远端更新时间和暂停归属，再允许一次操作。下次读取应命中新 result 的 marker。远端回包丢失先核对回执。人工更改、绑定替换、原工作区归属不可核实、已在途写入结果模糊均停止远端操作。普通 resume 路径继续应用原有检查。[已有结果的检查分支](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1009) · [原重试的身份和暂停核对](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1304) · [写前重新读绑定](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:695)

## 4. 纠正历史终态和删除授权

旧代码曾把三码写成账号停用。登录或检测会附带原始事件与派生清理授权，Sub2 验证还可直接写入状态为 `deleted_or_deactivated` 的官方事件。旧表中同一状态可能有不同原因。迁移要逐条分辨来源。[终态清空字段](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:393) · [Sub2 直接事件](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:884) · [派生授权格式](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:316)

| 原始证据 | 拟实施的匹配条件 |
|---|---|
| 登录 | `login_attempt:<id>` 指向本账号的已结束失败 attempt，精确原码和观察秒一致，排除后来成功已覆盖该结果的记录。源成功版本按该 attempt 之前的成功记录核对。核对原始官方页面是否独立明确个人停用。原码与页面冲突或仅有转述文字，保持锁定。|
| AUTH 检测 | `account_check:<id>` 对应同账号、已完成、实际发出的请求，原码能回链到 HTTP/SSE，观察时间与完成时间单位换算后吻合，指向同账号有效的成功版本。检查另一个错误字段是否存在独立真终态。|
| Sub2 直接事件 | `sub2-official:<binding>:<remote>:<version>:<operation>` 精确对应已确认的绑定、账号、目的地和成功版本，`source=official` 且机器码属于工作区三码。核对重复绑定和相反证据。源为 `cleanup_authorization` 的同格式键只支持验证派生关系，不能单独证明工作区误判。|
| 冲突和缺证 | 检索同账号的全部官方事件、本地废弃事件及可验证的原始失败。任一独立可信个人删停／废弃维持该终态。只有未回链的状态、模糊信号、同邮箱不同账号 ID、版本/身份/绑定对不上时维持锁定，记录排除原因。|

**两层隔离。** 拟将证实为纯工作区误判的账号从旧终态转为 `status='failed', sub2_policy='unknown'`，保留审计并追加唯一纠正事件，明确引用每个旧事件/旧授权 ID。资料清空的同时显示“需补资料”。有资料的可进入本地复核。保留旧账号 ID。纠正后从原账号的受保护资料入口补齐，普通 upsert 对仍锁定的墓碑继续拒绝。不可用一般账户级“解除封禁”按钮替代这项证据审核。[终态 upsert 防护](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:588)

对**仅由工作区授权触发**的旧 `cleanup_pending`，在同一事务以完整绑定元组及当前状态为条件，转为拟新增绑定状态 `cleanup_quarantined`。保留绑定 ID、远端 ID、operation、版本和原始事件，记录纠正关联。现有发送队列按状态选择，隔离行既不能被选入清理/导入，也不能沿旧任务再入队。同步收紧接收回调的通用状态更新，显式导入／补绑遇隔离返回“需核对原绑定”，不返回伪成功或以邮箱认领别的目标。未知原始授权、且没有确证个人删除资格的待清理绑定也隔离。这只停止破坏性动作，账号仍保持锁定。有独立真实清理依据时继续按该依据核验。[清理领取](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:965) · [通用更新现有条件](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1038) · [显式导入已有行](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:1999)

补资料复用现有管理员 `PATCH /api/history/{id}/credentials`，显式传 `auto_continue=false`，防止走原资料修复的付费恢复。保存成功后，提交同账号的手工本地复核批次。若提交失败可用原请求键重试，只显示资料已保存。后端校验当前账号已经通过纠正并成为非终态，再在同一账号锁中更新。独立真实删停、废弃或证据不足的墓碑仍由仓储终态校验拒绝。[资料更新入口](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/credential_repair.go:82) · [仓储终态防护](/Users/tokk/Desktop/KKAI_AUTH/internal/store/credential_repair.go:99)

| 隔离状态的兼容入口 | 拟修改处 |
|---|---|
| 状态同步和展示 | `syncAccountStatuses`、`listSub2AccountStatuses` 遇到隔离直接返回拟定的关联状态 `cleanup_quarantined` 与原目标 ID，标为不可调度，不参与无绑定发现或普通远端 404 持久化。DTO、账号历史详情、导入状态中文名都显示“原绑定已隔离，待核对”。[状态同步](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:625) · [状态批量读取](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:853) · [前端状态转换](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2412) |
| 匹配、导入、交付与恢复 | `linkExistingAccount` 和底层绑定写入拒绝覆盖隔离行。`reconcile`、`ensureDeliveryTask` 在查远端、比较邮箱或更新凭据前返回隔离原因。交付和恢复继续要求明确 `imported` 与可信原绑定。若账号重新取得 paid，后续普通导入仍看此绑定隔离。[匹配](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:805) · [对账](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:1716) · [交付](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account_delivery.go:173) · [恢复](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:566) |
| 删除、标缺失、迟到回调 | 通用 UPDATE、重试、删除终结、普通缺失识别均须限定预期状态与版本，不能把隔离重写成 imported、failed、cleanup_pending 或远端缺失。专用核对允许精确、独占元组下的可信 404 将隔离转为缺失。已证实新的个人终态时立刻终止 AUTH、清掉账号秘密。对隔离绑定另行核验新的个人终态授权和原目标，只有新授权有效才进入清理。账号硬删除或人工重导不能隐式解除隔离。[缺失状态更新](/Users/tokk/Desktop/KKAI_AUTH/internal/store/sub2_missing.go:56) · [删除终结](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:1703) · [账号删除门禁](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1504) |

| 隔离后经专用核对的结果 | 拟允许的后续转换 |
|---|---|
| 原目标可信 404 | 精确匹配原绑定并核实管理端结构化 404，标 `remote_missing`，保留原 ID 与审计。普通代理 404 或详情格式不符继续隔离。|
| 原目标仍存在，且新 Free 退池条件满足 | 专用验证在账号锁内重读原绑定和冻结的历史付费工作区，重新核对归属、版本、原调度状态及本次成功 Free。把本次合法 Free 清理授权绑定到**新**证据。只有通过原 R1 条件，才能从隔离进入本次 `cleanup_pending`。若原付费工作区或绑定版本已无法证明，保留 Free 档案与远端隔离。|
| 原目标仍存在，且新付费授权成功 | 另行核对原绑定身份、远端状态和既有恢复/交付授权，通过带完整元组条件的专用更新才可恢复 `imported`。只有此前许可仍有效时才续接写回和调度。人工暂停保持。|
| 已更换操作/账号、独占归属不明、远端不可读 | 保留隔离及原因。历史已可信记录为 `remote_missing` 的继续保持缺失。|

旧清理 worker 每轮重试第一条待清理任务。新代码必须同时修订权限生成和消费，生成时只有可信个人终态、独立本地废弃或现有 R1 各自可生成相应授权。消费时排除已纠正的旧事件和三个工作区码，替换按综合状态兜底的删除许可。合法旧官方页面只有能回链到可信个人删停证据才继续授权。远端写前及确认 404 前重新校验，新授权不得继承旧授权的去重键碰撞，引用原事件 ID 或新版本标识。冻结当前状态、版本、operation 对应不上即停止。[后台重试](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:321) · [旧删除许可](/Users/tokk/Desktop/KKAI_AUTH/internal/store/sub2_links.go:12) · [写前复核](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_import.go:1636)

## 5. 离线迁移、启动与回退顺序

拟实现的 CLI 只操作本地 SQLite。以下均为接口示例，路径指向开发者准备的离线副本和新输出文件。

```sh
python3 scripts/auth-reclassify-workspace-events.py --db ./auth.db --preview ./workspace-preview.json
python3 scripts/auth-reclassify-workspace-events.py --db ./auth.db --apply ./workspace-preview.json --backup ./before-workspace.db --receipt ./workspace-receipt.json
```

- `--preview` 与 `--apply` 互斥。预演只读，不接受备份、密钥或远端参数。生成 JSON 的 `format_version=1`、`migration_id=workspace-reclassification-v1`、判定清单、被核对的确切账号/版本/事件/绑定元组与期望旧值、按结果计数、`preview_sha256`。对版本、迁移 ID 与按稳定 ID 排序的清单做规范 UTF-8 JSON SHA-256。排除输出路径、生成时间和摘要字段自身。不要向清单写入凭据、邮箱、未脱敏错误原文。未取得额外 AT 到期证据的历史数据保持 NULL，此脚本不解密凭据。
- `--apply` 要求现存预演文件、独立新备份路径及回执路径。开始写入前检查 schema、应用数据路径与任一输出或 SQLite sidecar 不重叠、外键启用。用 SQLite backup 生成备份并做完整性检查。写事务内再次读取证据并复算摘要，匹配预演中的全部旧值后才写入。凑齐部分匹配不能部分提交。备份失败、证据漂移、摘要错误或条件更新计数不符时退出非零，数据库纠正零提交。
- 拟持久回执表 `workspace_reclassification_runs`。列为 `migration_id TEXT PRIMARY KEY NOT NULL`、`preview_sha256 TEXT NOT NULL`、`backup_sha256 TEXT NOT NULL`、`applied_at INTEGER NOT NULL`（UTC Unix 秒）、`receipt_json TEXT NOT NULL`。均无默认值且无外键。与纠正事务一并写入。回执列出修正账号数、撤销授权数、隔离绑定数、排除数、旧事件到纠正/新首行 ID 的关联和两个摘要。提交完成后原子输出到指定文件，文件写入失败可用原 `--apply` 参数从数据库回执重新导出。已提交且迁移 ID、预演摘要相同的调用优先返回原回执，退出零，写入次数为零，不再创建备份。同一迁移 ID 与不同清单冲突则退出非零。
- 拟实现的迁移测试命令为 `python3 -B scripts/auth-reclassify-workspace-events_test.py`。夹具包含 WAL、已有回执、导出回执中断、重复 apply、摘要篡改、独立个人终态与远端状态未知的旧授权。

1. **只读预演。** 拟实现脚本 `scripts/auth-reclassify-workspace-events.py`，默认使用 SQLite 只读连接，从可一致读取 WAL 的快照盘点账号、事件、当前成功版本、各类密文存否、绑定及未完成任务。按账号 ID 和被纠正的事件/授权 ID 输出判定、排除原因、冻结元组和摘要，不输出账号秘密或未脱敏的错误正文。现有 `store.Open` 会写启动收敛和回收任务，盘点工具单独打开数据库。[当前启动顺序](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:227)
2. **切换写者。** 停止旧进程和所有能写此库或执行远端清理的旧 worker，确认在途操作退出。记录仍可能已发送且未确认的远端删除。等新代码核对远端结果。使用 SQLite backup API 生成一致性备份，记录备份摘要、对应程序版本/密钥引用及预演摘要。普通文件复制须处理 WAL 一致性。[已有离线修复参考](/Users/tokk/Desktop/KKAI_AUTH/scripts/auth-undo-policy-backfill.py:106)
3. **应用事务。** 拟在独立迁移入口、任何终态收敛和 worker 之前安装向后兼容的字段并复算预演。版本、原始证据、当前状态或绑定与预演不同则中止并重新预演。任何拟更新项目都要断言受影响行数。在同一事务写账号纠正、原授权的引用与撤销、绑定隔离、旧任务终结、需补资料原因和迁移回执。已完成旧任务继续保存。重复运行识别相同输入与回执，返回原结果。首次迁移期间不给外部服务发送任何请求。
4. **启动新程序。** 调整 `convergeTerminalCredentials` 同时处理旧 policy 直接清密分支与旧事件码白名单。确证个人终态执行清理。已纠正与隔离记录不受旧证据驱动。无法证明原因的墓碑仍锁定访问，但不能仅靠旧 policy 继续进行不可逆清密。核对启动时的本地废弃回放、导入发送恢复和清理领取均尊重隔离。迁移未完成的新库须保留启动阻断或在正式开启 worker 前完成等价事务。连续重启两次后复核回执和待执行任务数量。[启动清密](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:225) · [废弃回放](/Users/tokk/Desktop/KKAI_AUTH/internal/store/discarded_history.go:12)
5. **回退。** 先停止新写者。只在备份时间点之后无待保留的合法变更时，恢复配套数据库备份、原加密密钥和旧程序。旧版仍具备原误清逻辑，须使旧清理/收敛保持停用或将恢复副本离线保留，修正后才能恢复受影响操作。切换后已有新的授权、终态或远端操作时，按回执和事实前向修复，先逐项协调这些变更。远端已经删除的数据不随 SQLite 恢复。禁止直接让旧程序打开已纠正的活动库。

## 6. 开发验收

在临时 SQLite 库、假 OAuth 与 Sub2 接口上执行。拟用测试前缀 `TestWorkspaceAvailability`（分类和复核）、`TestWorkspaceReclassification`（纠正及启动回放）、`TestFreeAccount`（归档）。断言包括打开列表触发的上游请求数、OAuth 次数、密文存否、结果版本、远端暂停/删除调用和重启后状态。以下均为拟实施验收。

| 场景 | 必须通过的观察 |
|---|---|
| Team → Free → Free。Free → 空。Free → Plus → 空。Pro → Free | 账号最多一行。来源、可用计数、历史保留和退出均按真实观察顺序。缺失历史来源不冒认降级。|
| 过期边界、刷新继承旧到期值、未知 AT 到期、同版撤销与旧版迟到撤销 | 使用当前 AT 到期依据。过期和当前阻断退出可用，旧版阻断不能覆盖新成功结果。列表和计数触发零 OAuth、零远端操作。|
| 三个工作区码分别经 OAuth、HTTP/SSE 和 Sub2 复检进入。裸 402、额度不足、代理错误、真官方码与 401 并存 | 三码保留密文、可进入本地复核。普通错误走原分类。独立真实终态仍清密。真正 401 自动恢复返回 Free 或付费时分别归档或按既有授权继续。|
| 同源事件重复、开关关闭后开启、同一工作区复核再失败、队列与 401 同账号竞争 | 同时最多一个有效登录。旧版本和重复回调失效。相同持续异常只安排一次自动复核。开关关闭或资料缺失时保留可见原因。|
| 手工复核付费、无绑定、人工停调、当前绑定变化、复核确认 Free | 普通付费复核无自动写回。无绑定可本地保存。人工暂停及变化的目标不得被启用。Free 仅在新的合法退池证据齐全时处理原绑定。|
| 旧库纯工作区终态、混合真封禁、本地废弃、无源事件、令牌已清、原目标缺失 | 只有纯工作区误判可纠正。已清凭据进入需补资料。原因不足仍锁定。已缺失绑定保留缺失，旧事件继续可审计。|
| 旧 `cleanup_pending`、旧派生授权兜底、worker 迟到“成功”回调、两次应用迁移、两次重启 | 旧工作区授权的远端删除次数为零，回调不能覆盖隔离。合法真终态清理照常。重复执行不新增审计、登录或远端操作。|
