# Free 账号功能测试与验收开发文档

2026-11-28 · 测试与质量角色 · 设计矩阵与实施验收

实际执行命令、通过结果、需求映射与环境验证边界见 [实施与验证记录](implementation.md)。以下保留开发前矩阵供逐项审查。

依据已确认的实现方案及当前工作区源码制定。本文中的新增测试名称、文件和命令属于拟实现契约，执行结果在代码完成后补充。本次开发文档交付按 L0 验证；实际功能涉及生命周期、并发、持久化迁移及管理接口，按 L3 风险组织定向验收。[实施方案](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-implementation-plan-20261128.md)

**1. 测试组织和可观察结果**

使用临时 SQLite 和现有 Go `httptest`、模拟登录、模拟 Sub2 服务。前端沿用 Node `assert` 和 `vm` 的离线交互测试。迁移用 Python 标准库临时目录和 SQLite 副本。测试数据统一使用 `example.test` 邮箱及固定假凭据，HTTP handler 记录请求和副作用计数。

只读接口测试默认关闭其他后台自动任务，按账号及请求关联统计副作用。需要验证自动恢复的用例再显式开启对应服务，避免把无关后台请求算作列表读取造成的动作。

断言应落在用户可观察的结果与持久状态上，包括当前成功 attempt、账号凭据版本、Free 查询结果、批次统计、远端请求次数和重启后的任务。只断言内部 helper 被调用、只核对函数返回 nil，均不足以验证本功能。

故障注入点包括 OAuth 开始前、上游返回后保存前、保存事务中、事务提交后响应前、原绑定暂停后、队列结算前。利用现有模拟与 channel 控制时序，避免靠长时间 sleep 使竞态“可能发生”。

当前仓库已有可复用测试基础。[恢复服务模拟](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery_test.go:341) · [账号锁测试](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery_test.go:181) · [前端离线交互](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account-checks.test.cjs:1) · [纠正脚本事务和回执测试](/Users/tokk/Desktop/KKAI_AUTH/scripts/auth-undo-policy-backfill_test.py:1)

**2. 套餐证据与 Free 查询矩阵**

拟使用 `TestFreeAccount...` 前缀，主要放在新增的 store 查询测试及 server API 测试中。

| 编号 | 输入与操作 | 必须满足的断言 |
|---|---|---|
| F01 | 当前成功 OAuth 为 Free、AT/RT 完整且本版 AT 未过期 | 列表只有一个 AUTH ID，状态 available，available 计数增加一，确认时间来自该 attempt |
| F02 | Plus→Free、Team→个人 Free，分别测试业务套餐别名 | 正确记录来源，保存个人工作区与新凭据，旧工作区不同不直接判身份冲突 |
| F03 | 新账号首次观察为 Free、旧历史观察不完整 | 分别显示 first_free 或 unknown，不能从缺历史推断原本是付费 |
| F04 | Free→空套餐 | 保留在 Free 视图，plan_unconfirmed，可用计数为零 |
| F05 | Free→Plus→空套餐 | 排除 Free 视图，进入合适的历史付费候选 |
| F06 | 当前成功为未知或付费，但更早存在 Free | 先选当前版本再判断，不能用旧 Free 记录计为可用 |
| F07 | 最新成功来源为 legacy 或缺少可信套餐观察 | 当前缓存 plan_type/free_local 不足以授予可用 |
| F08 | 同次 AT/ID Token 套餐矛盾，或身份冲突 | 前者为套餐待确认，后者阻止成功归档，既有凭据不被不可信结果替换 |
| F09 | AT 到期、到期时间未知、仅 RT 存在、仅 AT 存在 | 状态及可操作原因准确，均不进入可用计数 |
| F10 | token_refresh 未返回本版到期时间，accounts 仍留旧 expires_at | 不能借旧到期时间授予新凭据可用；新的到期字段及兼容处理生效 |
| F11 | 当前凭据明确撤销，与较旧凭据撤销各一例 | 前者需要重新确认，后者不影响当前已成功的 Free |
| F12 | 确认 Free 后网络超时、代理失败或限流 | 保留最后成功证据及账号，失败原因单列，不能写账号终态 |
| F13 | 官方账号删停、本地 discarded、工作区异常 | 前两者排除，工作区异常按新规则保留资料并可复核 |
| F14 | 重复读取、搜索、分页与状态过滤 | 无登录、远端请求或凭据解密回包，计数作用域按 API 契约一致 |
| F15 | 账号进入或退出 Free 后读取相邻页 | 稳定排序以 ID 破同值，单次响应的 matched_total、counts、rows 来自一致读快照，counts.total 的过滤范围符合契约 |

到期字段以生命周期文档最终命名为准。测试同时覆盖秒与毫秒转换、服务端时间及边界时刻，避免沿用当前账号行的旧缓存到期时间。[旧刷新保存行为](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1066)

**3. 自动恢复和工作区事件矩阵**

拟使用 `TestWorkspaceAvailability...` 前缀，并维护原恢复测试。

| 编号 | 输入与操作 | 必须满足的断言 |
|---|---|---|
| L01 | 当前版本 401、开关开启且符合原恢复条件，重登 Free | 原恢复链执行一次授权，Free 落库，零 Free 凭据写回或启用付费调度 |
| L02 | 相同入口重登付费 | 原绑定版本核对、写回、验证及允许的恢复调度继续成立 |
| L03 | 三个工作区/订阅码分别经登录、AUTH HTTP/SSE、Sub2 复检进入 | 每个入口保存原码及版本，保留个人秘密，冻结受影响绑定并提交或等待复核 |
| L04 | 裸 402、403 权限错误、429、网络错误 | 不能据此制造账号终态、Free 结论或工作区异常复核事件 |
| L05 | 401 同时有明确账号删除/禁用 | 真实终态优先，正确清密，零新的复核授权 |
| L06 | 自动恢复关闭或管理员人工暂停 | 自动行为遵守开关及暂停归属，明确手动本地复核按独立规则受理 |
| L07 | 同一异常跨 AUTH/Sub2 重复观察，重复登录仍是同一异常 | 持久化去重后只有一次自动授权链，重启不新开重复任务 |
| L08 | 旧异常回包晚于新成功凭据 | 保存诊断历史，不能冻结新凭据、覆盖新套餐或新绑定 |
| L09 | 自动工作区复核返回付费且有有效旧恢复授权 | 复用本次已保存凭据接续，验证源/结果版本转换，无第二次多余 OAuth |
| L10 | 自动复核返回付费，但原绑定已替换、缺失或人工暂停 | 保存本地结果，零错误对象写入、建号或越权启用 |
| L11 | 普通手动复核返回付费 | 本地保存完成，不能凭本次复核制造新的远端恢复意图 |
| L12 | Free 退池有历史付费与可信冻结绑定、有子账号、身份变化等各例 | 维持原退池边界，清理中断不影响本地 Free 保存，后续重试仍核对固定目标 |

以下旧用例含有已被本需求修改的预期，需要重写断言并保留真实账号终态的对照用例，不能只删除旧测试。

- `TestPaymentRequiredIsOfficialDeactivation` 改为工作区/订阅可复核，新增真账号禁用对照。[旧测试](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_test.go:51)
- `TestLifecycleTerminalCredentialConvergence` 中三类工作区码不再允许启动清密，同时覆盖历史纠正与真实终态。[旧测试](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy_test.go:119)
- `TestProbeClassification`、`TestDescribeErrorAccountStatus`、恢复 HTTP/SSE 分类及清理白名单测试同步调整。[探测测试](/Users/tokk/Desktop/KKAI_AUTH/internal/probe/client_test.go:126) · [登录错误测试](/Users/tokk/Desktop/KKAI_AUTH/internal/login/errors_test.go:177)

**4. 批次、任务及并发矩阵**

拟使用 `TestPlanConfirmation...` 前缀。API 状态枚举、统计和错误码以队列文档为准。

| 编号 | 输入与操作 | 必须满足的断言 |
|---|---|---|
| Q01 | 0、1、100、101 个 ID，重复 ID，非法 ID | 校验与去重口径确定，合法最大批次可受理，无半批事务提交 |
| Q02 | 同 request_key 同参数并发提交及完成后重发 | 返回同一批次；OAuth 次数不随请求重发增加 |
| Q03 | 同 request_key 不同参数 | 409，原批次及任务均不变 |
| Q04 | 所选账号全部跳过或已在处理 | 有稳定批次回执，可重复读取，不留下永远 active 的空批次 |
| Q05 | 两个不同批次含同一账号，停止后来的批次 | 同账号只有一个在途授权；后者没有前者任务的取消权 |
| Q06 | 无绑定、remote_missing、unknown policy、有正常 paid 状态 | 只要满足本地复核资格就能执行，不误用付费恢复入队门禁 |
| Q07 | 手动重登、自动恢复、资料更新、删除与本地复核交错 | 共享账号锁，忙冲突明确，过时任务不能覆盖新凭据 |
| Q08 | 源成功版本在入队与领取之间变化 | 任务按 superseded 结算，零新 OAuth |
| Q09 | 领取和 attempt 关联保存失败 | 零 OAuth，账号与任务回滚一致，无永久 running |
| Q10 | 暂时失败进入退避，其他账号排队 | next_retry_at 持久，尚未到期任务不阻塞后续可执行账号 |
| Q11 | 批次停止与成功提交同时发生 | 已提交结果可靠保留并计数，尚未执行的自有任务停止，状态最终收敛 |
| Q12 | 进程在开始前、OAuth 中、结果落库后及回包前重启 | 未开始可继续，已落库直接结算，中断按契约处理，无第二份成功记录或重复消费 |
| Q13 | 上游已返回但本地保存失败 | 记录中断或保存失败，无法证明完成时不得把不存在的成功凭据标为可用 |
| Q14 | 自动开关关闭、服务关闭、上下文取消 | 自动任务与显式任务按各自授权处理，HTTP 断开不取消后台批次 |
| Q15 | SQLite 单连接同时读写、短事务失败与提交结果不明 | 无事务内二次借连接死锁，未知提交先回读，不能盲目重复外部操作 |
| Q16 | 终态清理/Free退池在新复核运行期间触发 | 新队列被对应事务协调，永久终态不能被迟到成功解除，Free成功不能被错误结算成失败 |

并发测试使用有界 context，并记录登录次数、任务 ownership 和最后成功版本。时间推进通过可控时钟或传入 now，避免等待真实退避。当前 SQLite 仅有一个连接，事务中的共享 helper 必须使用同一事务。[连接约束](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:193)

**5. 存量纠正与重启矩阵**

拟使用 `TestWorkspaceReclassification...` 前缀，并增加生命周期角色指定的独立 Python 纠正工具测试。

| 编号 | 数据夹具 | 必须满足的断言 |
|---|---|---|
| M01 | 纯工作区码误判、证据及绑定完整 | 预览列出可纠正项，应用写纠正事件，保留原始事件和凭据 |
| M02 | 同账号存在真实官方终态或本地废弃依据 | 排除纠正，不能靠工作区事件解除真实终态 |
| M03 | 原始原因缺失、宽泛 status、账号/邮箱/版本错配 | 输出具体排除理由，零恢复资格 |
| M04 | cleanup_pending 与派生 cleanup_authorization | 转隔离并撤销旧执行资格，随后两次启动及 worker 扫描均零远端删除 |
| M05 | 已清密码/TOTP/令牌，或远端已删除 | 准确显示缺资料/绑定缺失，不虚构秘密和远端对象 |
| M06 | 已纠正账号补充资料并复核，真实终态尝试相同入口 | 前者可进入本地复核，后者继续拒绝 |
| M07 | 预览后出现新成功、绑定变更或独立终态 | apply 阶段发现漂移并停止或按工具契约跳过，不能套用过时预览 |
| M08 | 回执写入前 SQL 故障、重复执行 | 事务整体回滚，原备份保留；成功重放零新增纠正 |
| M09 | 带 WAL 的一致性备份、实例身份和权限 | 备份可打开且 integrity_check 通过，摘要匹配，秘密不进输出 |
| M10 | 新数据库由旧程序重新启动 | 开发文档明确配套回退约束，测试证明旧规则风险；实际回退用匹配的版本与备份 |

验证需从正式 `Store.Open` 入口至少启动两次，覆盖启动收敛先后顺序。仅直接调用新纠正函数成功，不能证明重启不会重新清理。[当前启动收敛顺序](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:231)

**6. API、前端及保密矩阵**

| 编号 | 场景 | 必须满足的断言 |
|---|---|---|
| U01 | Free入口首开、刷新、搜索、查看计数 | 只调用本地只读接口，原 history 轮询不间接触发远端同步 |
| U02 | 账号跨页选中、筛选变化、超过100、忙任务 | 选择规则清晰，提交项可预览，已有任务与跳过原因准确 |
| U03 | POST 响应丢失、页面刷新、重新打开 | 持久 request_key 回查同批次，通过活动批次列表恢复进度 |
| U04 | 旧 GET 晚回、401 管理会话失效、暂时断网 | 不覆盖新筛选结果，保留批次标识，显示重连/登录状态 |
| U05 | 停止批次、重试已失败账号 | 停止只针对本批 accepted 自有未完成任务，重叠项归原批次，已完成结果保留，再试使用新的明确请求意图 |
| U06 | 临近过期、客户端时间偏移 | 以服务端状态和时间为准，倒计时及计数一致 |
| U07 | 真账号终态、资料不足、隔离绑定 | 操作可用性及提示服从后端资格，不显示可绕过终态的恢复按钮 |
| U08 | 邮箱、错误原因含 HTML 和特殊字符 | 使用现有转义/文本节点，无脚本执行 |
| U09 | 普通列表、批次详情、浏览器存储和日志 | 无密码、TOTP、AT/RT、代理秘密、原始响应正文 |
| U10 | 未认证访问、新POST跨站/伪造Host、非JSON/超大body | 管理认证/来源校验与输入限制生效，无队列或账号写入 |
| U11 | 键盘操作、焦点、状态更新、空列表 | 控件可达，忙状态可理解，状态区域可由辅助技术读取 |
| U12 | 原历史页批量复活、导入、账号检测、初次Free重登 | 现有各入口行为回归通过，新后台复核不共用浏览器临时令牌结果数组 |

新增路径加入现有管理员边界测试数组。新静态资源同样经过应用认证。实际 DOM 使用 `free-accounts.test.cjs` 的离线 fixture 检查，最后用本地受控样例验证页面完整流程。[现有管理员边界测试](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/admin_auth_test.go:69)

**7. 拟执行的定向检查**

下列命令在对应实现及测试文件存在后执行。先确认测试前缀实际匹配，避免把零用例通过当作验证。命令只覆盖涉及的包或文件，各 Go 命令设置120秒上限；若首次编译或环境导致预计总时长超过五分钟，按全局约定先说明命令、原因和预计耗时并取得授权。

```sh
GOPROXY=off go test ./internal/accountstate ./internal/login ./internal/probe ./internal/store ./cmd/server -list '^(TestFreeAccount|TestPlanConfirmation|TestWorkspaceAvailability|TestWorkspaceReclassification)'
GOPROXY=off go test ./internal/store -run '^(TestFreeAccount|TestPlanConfirmation|TestWorkspaceAvailability|TestWorkspaceReclassification)' -count=1 -timeout=120s
GOPROXY=off go test ./internal/accountstate ./internal/login ./internal/probe -run '^(TestWorkspaceAvailability|TestAccountStatusForAuthError|TestDescribeErrorAccountStatus|TestProbeClassification|TestProbeSSE|TestProbeFragmentedStreamAndTruncatedHTTPError)' -count=1 -timeout=120s
GOPROXY=off go test ./cmd/server -run '^(TestFreeAccount|TestPlanConfirmation|TestWorkspaceAvailability|TestWorkspaceReclassification|TestSub2RecoveryChangesWorkspaceAndPlan|TestSub2RecoveryLogsInAppliesProbesAndRestoresSchedule|TestSub2RecoveryPreservesManualPause|TestSub2RecoveryDoesNotUseRefreshEndpoint|TestSub2RecoveryRechecksRemoteOwnershipAfterLogin|TestSub2RecoveryRechecksLocalBindingAfterLogin|TestAdminLoginAndSessionBoundary|TestFirstFreeLogin)' -count=1 -timeout=120s
GOPROXY=off go test ./internal/store ./cmd/server -run '^(TestLifecycleFree|TestLifecycleTerminalCredentialConvergence|TestOfficialSub2CleanupFence|TestDeleteDeletedAccount|TestSub2Recheck|TestHistoryRelogin|TestRunWithHistoryRejectsSameEmailWhileActive|TestRecoveryLeaseExcludesNormalLoginAndDelete)' -count=1 -timeout=120s
node --check cmd/server/free-accounts.js
node cmd/server/free-accounts.test.cjs
node cmd/server/client.test.cjs
node cmd/server/account-checks.test.cjs
python3 -B scripts/auth-reclassify-workspace-events_test.py
git diff --check
```

迁移测试命令由生命周期文档指定，与上述矩阵一起记录结果。并发用例若已能确定性复现状态冲突，先执行这些定向用例；需要 race 检查时只运行新复核及关联账号锁的用例。全仓 `go test ./...`、全量 lint/build 不属于这组默认检查。

**8. 完成交付证据**

每条 F/L/Q/M/U 用例对应具体测试名或人工步骤、结果和未覆盖原因。回归命令记录原文、退出码及实际匹配测试。仅有模拟结果时注明模拟范围，生产样本结果由后续实际执行补充。

开发完成前检查角色文档中的新字段、API 枚举、状态、计数、迁移顺序及前端文案是否全部落入实现。任务闭环须包含终态清密、新队列取消、Free成功结算、源版本变化、批次结束、关闭页面和进程重启。

当前文档阶段的验证仅为文档格式、文件链接和跨角色契约一致性检查。运行时代码、真实授权、生产存量及发布结果留待对应实施阶段验收。
