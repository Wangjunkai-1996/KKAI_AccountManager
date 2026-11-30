# 生图批量登录验证与发布开发说明

> 2026-11-30 状态更新：本地代码与定向联调已完成，详见[实施记录](implementation.md)。下文保留设计规格和验收要求；真实登录、出图、发布与实际回退构建尚未验收。

本文由测试与发布负责人使用。当前交付为开发文档，以下新用例、脚本改动、浏览器交互和真实闭环都待实现。既有源码与测试路径已经核对，实际执行结果应另存实施记录。[总方案](../image-batch-login-plan-20261130.md) · [共享契约](contract.md)

**验收从正常页面及HTTP入口贯穿到目标回执。**

建立临时 SQLite并通过正常初始化执行迁移。HTTP测试使用`httptest`挂载真实管理员包装与拟新增路由，网页登录用现有可注入函数返回合成凭据，目标管理接口用可控HTTP服务实现现有协议。记录普通OAuth、Web登录、Sub2写入、目标PUT和目标点查的调用次数与操作号，避免只检查队列创建成功。

测试中必须经过账号保存、后台领取、登录结果保存、目标接收和最终回执结算。目标返回的200／202与业务接入完成分别断言。首次正常用例要求普通成功历史数量为0，Web登录调用1次，目标活跃绑定1个，普通OAuth及Sub2交付调用为0。[现有服务测试注入点](../../cmd/server/image_supply_test.go) · [已有临时store夹具](../../internal/store/store_test.go)

| 用例 | 拟新增精确测试名 | 主责任与必须观测的终点 |
| --- | --- | --- |
| T01 | `TestImageBatchLoginFreshAccountEndToEnd` | 服务负责人，经POST到worker到精确验收，无普通历史的新号成为可用绑定 |
| T02 | `TestImageDirectValidationOutcomes` | 服务／目标负责人，正额度、零额度、未知额度分开，GET读取不调用上游 |
| T03 | `TestImageBatchLoginConcurrentReceipts` | 存储负责人，同键、异键、普通自动供应竞争只产生一个当前登录意图 |
| T04 | `TestImageBatchLoginExistingBindingControls` | 存储负责人，已有健康／在途关联，人工暂停／移除／终态有明确拒绝 |
| T05 | `TestImageBatchLoginCredentialConflict` | 存储／前端负责人，旧输入未被覆盖，空TOTP沿用，显式清除只来自维护入口 |
| T06 | `TestImageDirectInputRevisionAndOrdinaryObservation` | 存储负责人，实际输入变化使旧输入过期，普通其他工作区观察不取消直登 |
| T07 | `TestImageDirectSupersededUnknownWrite` | 服务负责人，发送检查点前后分别崩溃，旧操作缺席不阻挡新意图，迟到旧PUT被目标版本拒绝 |
| T08 | `TestImageDirectPauseDuringValidation` | 服务／前端负责人，停止提交与暂停／移除各自生效，当前意图最终有对应回执 |
| T09 | `TestImageDirectReauthorizationDeduplicates` | 存储负责人，同一失效版本只触发一次重登，零普通历史仍可恢复 |
| T10 | `TestImageDirectReviewDoesNotCreateOrdinaryLogin` | 服务负责人，实时观察与定时复核两个入口都覆盖，普通OAuth复核调用为0 |
| T11 | `TestImageDirectTerminalEvidenceScopes` | 生命周期负责人，Web登录当场终态、已安装目标终态、迟到证据、普通版本0及本地修改资料分开断言 |
| T12 | `TestImageBatchLoginPauseAndTrialBoundaries` | 服务负责人，自动关可主动继续，批量不得取得诊断权限，精确单号诊断才能解除登录熔断 |
| T13 | `TestImageDirectCredentialRepairTargets` | 存储／服务负责人，双用途资料编辑分别续跑、只保存、重启续跑、RT轮换都可归属 |
| T14 | `TestImageDirectMigrationAndLegacyTasks` | 存储负责人，旧表迁移两次、旧任务零输入修订与新任务正修订规则一致 |
| T15 | `TestImageDirectOverviewAndReceiptHistory` | 存储／前端负责人，按账号交集统计覆盖，原操作结果与当前额度各自归属 |
| T16 | `TestImageBatchLoginHTTPBoundary` | 服务负责人，会话、来源、请求体、空值、重复JSON键、超限、查询读失败和回执脱敏 |
| T17 | `TestImageBatchLoginRetryPreconditions` | 存储／前端负责人，同键重放原结果，新键重试比较原操作与控制修订，重载保留字段 |
| T18 | `TestImageDirectRollbackCredentialRevision` | 发布／存储负责人，兼容回退期间改资料，再升级后的旧任务被拒绝 |

T03、T06、T07、T08、T13至少各有一个可控同步场景。用channel或显式事件控制竞争窗口，避免依赖碰巧发生的`time.Sleep`。断言真实HTTP调用与最终数据库状态，并打开数据库新连接／新store实例复验持久结果。

**历史结果、新任务关系与真实额度需要独立断言。**

`result_json`写入只发生在精确验收、确定负向验收或更高版本确认时。给旧任务先写入`installed`，再建立更高版本暂停，查询旧请求应同时返回原结果、`relation=superseded`和当前目标状态。另一个用例让旧请求从未获得生效证据，查询应为`superseded_unconfirmed`。历史空对象返回`unknown`，当前目标额度通过`binding_operation_id`归属。

任务进度另断言`task_state/task_phase/task_reason`。网页登录尚未成功、没有目标快照时，原任务也有固定失败原因；后续任务改变绑定原因后，旧请求仍读取自己的`last_reason`。新尝试／成功推进清理旧临时诊断，旧任务被替代时保留诊断。未知诊断返回固定码，旧库无证据保持`null`，既有任务意图`reason`不被覆盖。

目标可能在验收后、AUTH读取前就返回当前凭据失效。精确版本与失效观察证明该版本曾安装时，原操作可结算`installed`，当前状态为`reauth_required`并按原来源登记一次恢复。若仅接收待验收或观察版本不匹配，继续等待／核对。[原对账与恢复](../../internal/store/image_supply.go)

**直接相关的既有回归必须跟随调用点变更。**

| 实际现有测试 | 回归目的 |
| --- | --- |
| `TestImageSupplyPaidToFreeAndCredentialIsolation`、`TestImageSupplyAutomaticallyEnrollsFreeObservations` | 原普通Free来源的供应和凭据隔离 |
| `TestImageSupplyRejectsStaleLoginAndRemoteRevision`、`TestImageSupplyRecoversLostReceiptAfterRestart` | 操作与版本校验、丢失回执后恢复 |
| `TestImageSupplyLoginBreakerIsIndependentFromManagementPause` | 登录熔断与管理暂停分别恢复，适配新增`breaker_trial`显式来源 |
| `TestImageAccountReviewResumesFreeOnce`、`TestImageAccountReviewHonorsFinalState` | 普通来源复核仍可恢复且服从暂停／终态 |
| `TestRetireImageLoginAccount`、`TestLifecycleTerminalCredentialConvergence` | 原正版本终态与重复清密规则 |
| `TestCredentialRepairPersistsEditsAndContinuationAtomically`、`TestCredentialRepairRecoveryHandoffIsAtomicAndNotReplayed` | 原Sub2资料修改与持久续跑 |
| `TestCredentialRepairUsesNewCredentialsAndQueuesDelivery`、`TestHistoryCredentialPatchValidationAndSecrets` | HTTP资料维护兼容与秘密边界 |
| `TestFirstFreeLoginBudgetAndDelivery`、`TestRunWithHistoryRejectsSameEmailWhileActive` | 普通入口继续原有行为，共享账号互斥 |
| `TestAdminLoginAndSessionBoundary`、`TestFreeAccountAPIReadOnly` | 登录管理边界与本地只读查询 |

这些名称来自当前[store测试](../../internal/store/image_supply_test.go)、[自动供应测试](../../internal/store/image_supply_auto_test.go)、[来源复核测试](../../internal/store/image_account_review_test.go)、[终态测试](../../internal/store/image_login_terminal_test.go)、[生命周期测试](../../internal/store/lifecycle_policy_test.go)、[资料修复存储测试](../../internal/store/credential_repair_test.go)、[服务测试](../../cmd/server/image_supply_test.go)、[资料修复HTTP测试](../../cmd/server/credential_repair_test.go)、[普通首次登录测试](../../cmd/server/first_free_login_test.go)、[历史测试](../../cmd/server/history_test.go)、[管理员测试](../../cmd/server/admin_auth_test.go)及[Free查询测试](../../cmd/server/plan_confirmations_api_test.go)。

前端用现有Node假DOM、HTTP记录、内存sessionStorage和可控计时器，在正常按钮入口覆盖T03–T05、T08、T12、T13、T15–T17。检查输入资料只出现在原输入／编辑区，结果DOM、导出、日志和sessionStorage没有测试秘密标记。403可能为纯文本，页面按HTTP状态终止提交，避免把JSON解析失败当成可自动重发。[前端验证范围](frontend.md)

**验证命令只覆盖实际改动及直接依赖。**

以下是实施后计划执行的定向命令，本次文档工作尚未运行。新增测试落盘后先核对用例确实被选择，避免`-run`匹配为空被误报成功。测试耗时当前未测，执行者依用户规则说明命令、范围与估计耗时，并在未知耗时或超过五分钟时先取得明确批准。

```sh
go test ./internal/store -run 'Test(ImageBatchLogin|ImageDirect|LoginCredentialsRevision)' -count=1
go test ./cmd/server -run 'Test(ImageBatchLogin|ImageDirect)' -count=1
go test ./internal/store -run 'Test(ImageSupply|ImageAccountReview|RetireImageLoginAccount|LifecycleTerminalCredentialConvergence|CredentialRepair)' -count=1
go test ./cmd/server -run 'Test(ImageSupply|FirstFreeLogin|CredentialRepair|HistoryCredentialPatchValidationAndSecrets|RunWithHistoryRejectsSameEmailWhileActive|AdminLoginAndSessionBoundary|FreeAccountAPIReadOnly)' -count=1
node --test cmd/server/image-batch-login.test.cjs cmd/server/client.test.cjs cmd/server/free-image-supply.test.cjs cmd/server/image-supply-quota.test.cjs
```

并发用例按最终文件所在包，分别对T03、T07、T13的精确名称增加一次`-race`，同输入已通过的普通用例不重复运行。测试失败先修正并重跑失败或最近相关范围。实现后若修改登录资料版本的其他调用点，再补其直接依赖测试。全仓test/lint/build遵守用户的单独批准规则。

生图目标源码保持现有协议时，以AUTH模拟目标和固定DTO契约验证为主。若实际实现改动目标，额外执行受影响目标用例。已核对可用的目标测试包括`test_receipt_replay_does_not_roll_back_rotated_credentials`、`test_missing_quota_is_distinct_from_verified_zero`、`test_free_default_account_allows_omitted_structure`、`test_terminal_from_old_active_drain_requires_trusted_personal_endpoint`和`test_private_api_remains_readable_without_digest`。运行环境与依赖沿目标项目现有配置，命令按精确用例选择。[目标测试文件](/Users/tokk/Documents/Codex/chatgpt-web-image/tests/test_http_managed.py)

**发布脚本也需要识别新增任务，当前源码存在待补落点。**

| 当前脚本／函数 | 已核对的缺口与实施要求 |
| --- | --- |
| `auth-stage-release.py / prepare_candidate、launch` | 当前数据库隔离不处理`image_tasks`，旧修复只覆盖`queued/checking`，还需覆盖现有`retry_wait`和新增生图修复状态。副本中取消复制任务并清理载荷，显式处理`superseded_pending`。`launch`目前继承父环境，候选与回退兼容进程共用该入口，两个进程均须使用净化后的环境及隔离目标 |
| `auth-deploy-release.py / counts、assert_idle` | 当前未统计生图任务，`assert_idle`会把计数表中任何非零整数当作阻断。新增阻断计数与非阻断报告分别保存：运行任务、已发送且结果未核实的写入、生图修复实际执行阻止切换；未派发队列及已证明无写入风险的可恢复只读记录只报告。停服前、停服后均复查 |
| `auth-free-release-check.py / ASSETS、HTTP helper` | 当前静态清单只含旧页面脚本，helper只支持无body的GET。补新资源嵌入路由与hash，以及同源管理员POST查询。用合法但不存在的请求键验证200／`found=false`；空数组应400。两新接口未登录应401 |
| 同脚本`ROW/list_counts` | 精确字段白名单需与实际新增来源、展示字段同步，保证统计分母和交集逻辑被验证 |
| `auth-stage-release_test.py`、`auth-deploy-release_test.py`、`auth-free-release-check_test.py` | 扩展现有离线脚本测试，模拟旧schema、新schema、未决生图任务和新静态资产；分别验证候选与回退兼容端口不继承生产写配置，故意引入SQL失败须拒绝隔离成功，不访问生产 |

源码依据见[候选隔离](../../scripts/auth-stage-release.py)、[发布计数](../../scripts/auth-deploy-release.py)、[Free验收脚本](../../scripts/auth-free-release-check.py)。这几份文件当前可能含其他任务的本地修改，实施者先核对差异，只集成此次必要行为。

候选副本的隔离与正式数据库的未决操作恢复使用不同输入。隔离副本可以取消复制的任务并清空副本载荷，正式数据库继续按任务版本对账。候选和回退兼容进程均连接隔离目标，正常生产管理密钥与生产来源配置不得从父进程或systemd配置中意外继承。用临时无密目标记录两个进程的所有调用，证实初始化没有写入生产目标。旧schema按明确的表／列存在性分支处理，不能吞掉`OperationalError`后宣称隔离成功；启动前再次核对副本无残存可执行任务。

未派发持久队列和正在执行的远端操作分别记录。正式切换前停止新受理／领取，对已发送未知写入完成有界核对。确实仍未决的操作保留操作ID、版本与恢复证据，按现有运行手册的在途门禁阻止切换。`superseded_pending`仍需根据发送检查点及远端版本证明判断，名称中的“只读核对”不代表原PUT已经结束；不能直接算作已结束或清空它来制造门禁通过。带未来到期时间的队列只在worker确实停止领取、任务可由目标构建正确恢复时作为非阻断记录保存。

**真实验收沿AUTH的systemd发布流程执行。**

1. 发布时重新读取实际运行版本、服务身份、配置、入口及生图目标，取得一致性备份和无密基线。已保存历史记录只用于比对。
2. 在Mac按当前手册构建程序及浏览器smoke，使用新的release目录，核对候选／回退版本的文件权限和资源hash。
3. 在隔离候选中完成正常HTTP与真实页面的功能验收，使用单个获准账号与隔离目标完成网页授权、目标身份／Free／额度核验和一张实际图片。新号的普通成功历史与Sub2写入仍为零。
4. 按实际服务用户验证Node、driver、Chrome及有头／无头运行。通过发布在途门禁和数据库完整性后切换，核对有效路由、socket、管理员边界及后台巡检。
5. 正式新入口从一个新号推进到小批，记录每项request／operation／管理与凭据版本、最终验收、额度和明确失败原因。即时及至少一轮巡检后的延迟快照都检查。
6. 对实际登录失败、浏览器权限、目标鉴权、系统熔断、存储错误、未归属操作和原Sub2自动任务进行聚合审阅，逐项解释业务失败与系统故障。只读健康响应不能替代真实接入和出图证据。

AUTH运行手册明确禁止自动回滚，失败先保留证据并诊断。若后续用户明确要求回滚，切回前再次确认在途单次任务归零，切回已验证兼容构建，保留业务库与目标已接受版本。兼容构建必须识别直登来源／新增未决状态，并继续维护输入修订或冻结相应写入。现有脚本以staging时的`current`作为回退身份，兼容探测仅覆盖旧版`/ready`及`/health`。T18必须针对实际将要切回的构建在数据库副本验证：若现有基线不能通过，先按既有发布工具使兼容构建成为真正回退基线，或明确适配并验证脚本的回退目标。仅准备旁路构建不足以宣称回退就绪。[现行发布与回滚原则](../../SYS1_DEPLOYMENT.md)

**完工记录需要使每一项结果可复核。**

实施记录按T01–T18列出真实用例名称、精确命令、退出结果、被检查的源码版本与剩余验证缺口，说明全量套件是否运行。发布记录另列候选、正式、延迟检查及回退就绪证据。凭据、提示词、原始上游错误和完整响应不写入记录。全部设计项完成后才能把本文中的待实现状态更新为已实施。
