# 验收、兼容与回退

[总览](README.md) · [共享契约](contract.md) · [后端](backend.md) · [对账](reconciliation.md) · [前端](frontend.md)

本页是实施后的测试计划。固定对比 `104acfe` 与 `80795e1`。使用临时 SQLite 数据库、可控时钟、本地 HTTP 模拟、合成账号和页面测试夹具。测试过程不依赖真实账号、第三方登录或任何人处理异常。

## 16 个文件逐项交接

文件名来自 `git diff --name-only 104acfe 80795e1`。每行列出应保留的功能或需要纠正的行为，编号对应下方验收场景。

| 文件 | 交接内容 | 场景 |
| --- | --- | --- |
| `cmd/server/client.js` | 暂停和移出用中性文案，不能从协议原因推断发起人或完成时间。核对历史页待办 | A2、B1 |
| `cmd/server/free-image-supply.js` | 开关、暂停和调度独立，渲染有效快照、来源、额度、复查计划和诊断，识别历史操作停止 | A2、A3、C1、C4、D1、E1 |
| `cmd/server/free-image-supply.test.cjs` | 保留并行刷新、超时、空页、排序、分页、开关和受控操作测试 | A2、C1、C4、E1 |
| `cmd/server/image-batch-login.js` | 区分原操作、当前绑定和移出确认，修正临时观察误判，停止项无待办 | A2、B2、D1、E2 |
| `cmd/server/image-batch-login.test.cjs` | 覆盖新旧响应、乱序、错误归属、查询失败、历史时间线、额度复查和会话恢复 | B2、D1、E2 |
| `cmd/server/image_batch_login_test.go` | 保留首次等待和第二次停止。把候选删除的永久移出、404 和错误回执断言移到真正终态用例 | A1、B2 |
| `cmd/server/image_supply.go` | 拆分停止和移出，单独处理正式终态。统一同步错误分类、暂停保存与清单降级 | A1、A3、B1、C2、C3、C4、E1 |
| `cmd/server/image_supply_sync_test.go` | 验证 GET 与 PUT 诊断、存储中断归类、分页和完整性暂停不会因成功扫描消失 | C1、C2、C3、C4、C5 |
| `cmd/server/image_supply_test.go` | 邮箱验证正例增加阶段与同轮证据，覆盖错误阶段、资料更新、发送前阻止 | B1、B3 |
| `internal/store/image_batch_login.go` | 回放原操作、精确关联两种移出，复用调度判断，停止后禁重试 | A2、A3、B2、D1 |
| `internal/store/image_batch_login_test.go` | 保留普通未知额度和已核验未上报两组用例，增加汇总与并发断言 | A2、A3、D1、D2、D3 |
| `internal/store/image_login_terminal_test.go` | 普通失败保留主档，无跨项目清理。正式终态仍验证身份与当前修订 | A1、B2 |
| `internal/store/image_supply.go` | 失败事务、旧队列、配置保护、诊断、当前任务、行和总计共用规则 | A1、A2、A3、B1、B3、C1、C3、C5、D2、D3、E1 |
| `internal/store/image_task_history.go` | 区分安装证明和调度证明，核对身份、额度、版本、被替代结果和原操作停止证据 | A2、B2、B3、D2、D3 |
| `scripts/auth-free-release-check.py` | 保持字段白名单、首页一致性及脱敏输出，增加调度、停止和额度组合约束 | F1 |
| `scripts/auth-free-release-check_test.py` | 独立构造新旧数据、合法空页、坏组合与隐私反例 | F1 |

关联调用方也需核对。进度存取见 [image_login_progress.go](../../internal/store/image_login_progress.go)，资料续办见 [credential_repair.go](../../internal/store/credential_repair.go)，独立核对和已有用例见 [plan_confirmations.go](../../internal/store/plan_confirmations.go) 和 [image_account_review_test.go](../../internal/store/image_account_review_test.go)，额度合并见 [image_usage.go](../../internal/store/image_usage.go)。HTTP 层包括[批次入口](../../cmd/server/image_batch_login.go)、[列表客户端](../../cmd/server/image_supply_client.go)和 [Free 清单](../../cmd/server/plan_confirmations.go)。[额度组件](../../cmd/server/image-supply-quota.js)与两个页面一起验收。16 个文件只界定候选差异，实施范围按实际调用链确定。

## 可执行的验收场景

先固定两条回归。候选的 `TestImageDirectChallengeRetry/default` 要求第二次安全验证后没有控制任务，候选实现却可能取消原操作并排队移出。另一条用有效 `ready` 快照、正余额、`schedulable=true` 和历史 `transient` 超时，复现批次页与供应清单判断不同。修复前保留失败证据，修复后用同一输入复验。

| 编号 | 合成输入与故障注入 | 应同时断言的结果 |
| --- | --- | --- |
| A1 | 首次和重复安全验证、超时后首次验证、网络预算耗尽、错误输入、身份冲突、普通 401、重复回调和中断。分别覆盖 `credentials_missing`、`credentials_incomplete` 以及停止与熔断同时发生 | 原有等待期间不提前执行。仅在已达停止条件且无同轮失败证据时按未知结束。关停中断保留原处理，不计挑战。停止后主档保留，无清理、移出、待办或重新排入 `retry_wait`。有效事件只计一次，熔断保持生效 |
| A2 | 未交付登录停止时证据完整、缺失或损坏。切换设置、资料续办、同步、重启，绑定更新后重放动作键和批次键，再换键重试 | 原任务独立投影 `operation.stopped` 和 `login_progress.stopped`。新旧任务停止状态互换时不串用。有证据为失败，缺证据为未知，均只计一次结束。损坏不放行。无新任务或 `manual_action`，不改新修订 |
| A3 | 普通 Free 一次性核对成功、失败、无可确认结果、共享其他业务的核对、后继登录再次失败。核对处理中重启并重复结算，批次以 `already_running` 关联核对 | 核对只发起一次。成功保留后继，后继再次失败只结束该次登录。核对最终失败或结果无法确认且无后继时，同事务结束生图核对与关联原登录，保留各自证据。仅将原需处理的生图独占核对终止失败归为 `PlanFailed`。其他拥有者原结果不变。已停止核对返回 `current_task.stopped=true`，对应批次 `task_stopped=true`、`login_progress=null`。没有重试、待办或移出 |
| B1 | 直登邮箱验证正例，与错误阶段、临时响应、其他来源、过期领取代次对照。注入关联保存失败和重复结算 | 正例仅一项非永久任务，原失败和申请同事务提交。落库失败全部回滚，非正例不移出。仅排队时无已移出事件 |
| B2 | 两类移出分别注入未发送、404、错绑定、错操作、错修订、错误永久标志、正确回执、重复回执和重新接入 | 仅精确回执确认，确认时间不后移，两套历史不串用。重新接入只改变当前绑定。官方终态保护与历史过滤保持有效 |
| B3 | 旧移出未发、已发未决、升级前已被 `retry` 原地改成 `automatic=0` 或另建同意图任务。对照独立管理员移出、永久退役、后续更高修订。关闭接入并重启 | 单凭 `operator_remove`、标志或动作回执不能证明来源。旧任务缺原始依据时在重试、领取和发送前均被隔离，不阻塞队首。已发只读核对。更高版本不证明旧操作成功。独立指令与退役不受影响 |
| C1 | 冲突后再次保存同一事件、独立再冲突、配置错配再恢复、切换开关、重启、空列表成功、无诊断旧库 | 首次时间不变，计数去重，历史未知保留。最近成功同步时间可以前进，完整性暂停保留，缺行不能显示为可调度 |
| C2 | 第二页超时、倒退游标、末次提交失败、上下文中断与正常上下文的同类数据库错误、存储 I/O 故障 | 未完成不推进成功时间。可重放中断只报同步错误，真实存储故障停写。工作进程暂停时仍有独立自动核查，重放不重复计数 |
| C3 | 同数不同集合、跨页变化、旧冲突无证据、未决写、新冲突与解除并发、审计写入失败、完整匹配 | 证据不足自动隔离并复查。只有证据充分且代次未变时自动解除一次。审计失败回滚，开关、熔断、其他暂停与已结束任务保持 |
| C4 | 目标两种存储的合成列表分别给出 25 条单页、26 条跨页。跨页逐页返回同一 `snapshot_revision`，再分别缺失、换版、末页后复读变化、超时和中途重启 | 单页显式末页可兼容旧目标。跨页稳定且复读一致时自动解除。缺版本仍可普通同步，保持隔离并复查。补齐证据后从头核查再自动解除。覆盖全部六种 `recovery_block_reason`，GET 与 PUT 一致，诊断不增加冲突计数，解除时清空 |
| C5 | 原始 JSON 对照末页 `next_after_account_id=null`、缺键、重复键、非法类型、越界、空页带游标或续页为空。核查中另发新一轮同步失败、缺行或停写，延迟旧核查结果 | 仅显式空值能结束列表。无效游标不更新成功时间、不解除暂停。时间和覆盖按同轮生效，失败或新缺口不被迟到结果覆盖。缺行只降级已知行，范围不明则整池待同步 |
| D1 | 用同一份有效快照依次改变观察、阻断、版本、同步状态、开关、暂停和时间边界 | 提交、重放、错误体、查询、两种清单与操作回执同判。非阻断临时观察允许有效快照，未知阻断、同步故障与过期一律撤下可调度标志 |
| D2 | 已知正数、零、未上报、缺键、空值、查询失败、冲突模式、用量回退、相同版本新检查和跨周期 | 分别核对安装、当前可用、已知小计和未知项。复算[契约样例](contract.md)，保留累计历史、冷却、计划与排序，不从旧余额补出可用性 |
| D3 | [公开额度片段](reconciliation.md)经原始 JSON 解码并落库重读。变更检查时间为未来、缺失、两者不等或同旧超过一小时。重置时间取缺键、显式空值、检查时刻及读取时刻前后各一微秒和恰好相等。另测受阻、失去覆盖和同步超龄 | 首次缺证明不认定安装。后来观察变化只撤下可用性，保留已确认历史。未上报无一小时限制。有效空重置可用，跨周期到点即失效，旧周期不误伤。核对 `ready` 和两种未知计数的增减，已知余额小计不变 |
| E1 | 设置与清单两种返回顺序、超时、读取失败、过期、翻页、搜索排序。设置先健康，随后发生停写或同步错误，清单分别返回搜索空页和非空页。对照局部缺行和汇总标记缺失、非法 | `overview_stale=true` 立即撤下全池当前数值及行可调度提示。缺失或非法时隐藏当前汇总，行仍独立判断。仅明确为假且同轮设置、时间健康时展示全池合计。局部缺行不计入可用。乱序不覆盖新值，焦点保留，旧按钮不能越权写入 |
| E2 | 轮询与提交交错、重复键、会话恢复、停止提交、未知结果、身份错误和服务异常。三类停止回执分别带新时间线、旧等待步骤或无时间线，重放旧动作时更换当前绑定 | 登录步骤按原证据为 `failed` 或 `unknown`，独立核对为 `skipped`。三者的后两步均为 `skipped`。无倒计时、待办和重复失败。原键查回执，不自动重发。分组、进度、选中行与通知一致，隐藏页面停止轮询，缓存和导出不含登录资料 |
| F1 | 正常非空行与空页、正总数空行、额外嵌套字段、缺失或非布尔的 `overview_stale`、非布尔调度值、停止仍有重试、矛盾额度 | 正例通过，坏数据被固定错误拒绝。输出只含现有汇总和静态摘要，禁止回显行、账号、密钥或原始错误 |

## 检查脚本和兼容

在 [validate_image_supply_page](../../scripts/auth-free-release-check.py) 的顶层精确白名单中加入必填 `overview_stale`，用 `type(value) is bool` 校验。为真时禁止任何行仍可调度。`IMAGE_OVERVIEW` 原整数集合不变。新版本发布检查拒绝缺键，页面读取旧版本时仍可保守降级。首页检查的 `total` 为本次查询匹配数，搜索无匹配时可为零且全池汇总非零。

在 `validate_image` 保持 `image_supply=null` 合法。新版本非空对象必须有布尔 `schedulable`。显式为真还要求 `ready`、未过期、无阻断和合法正余额或满足契约的未上报组合。拒绝把布尔当数字。将可选布尔 `stopped` 加到 `current_task` 的可选字段中，校验为真时无重试时间、无重试动作且 `required_action=none`。测试夹具独立声明预期字段，避免和白名单一起漏检。

旧版页面或检查器可能不认识新字段。按版本配套验证后端、嵌入脚本和检查器，保留页面对旧回执的兼容。现有发布检查只查询不存在的批次键，无法证明实际进度正确，必须由本地已存在请求的合成用例覆盖。保留静态资源摘要、匿名边界、首页元数据、来源计数和进度版本断言。

## 实施后定向命令

按改动范围选取。下面的匹配式覆盖已有测试入口，新增场景按相同前缀命名或补充精确测试名。核对每组实际命中的用例，零命中不能视为通过。

```sh
go test ./internal/store -run '^Test(ImageBatchLogin|ImageDirect|ImageLoginRejection|RetireImageLogin|ImageSupply|ImageOperationHistory|ImageAccountReview|ImageRemoteAccount)' -count=1 -timeout=90s
go test ./cmd/server -run '^Test(ImageDirect|DirectImageLoginFailure|ImageBatchLogin|ImageSupply|FreeAccountAPIReadOnly)' -count=1 -timeout=90s
node --test cmd/server/free-image-supply.test.cjs cmd/server/image-batch-login.test.cjs
node --test cmd/server/image-supply-quota.test.cjs cmd/server/client.test.cjs
python3 -B scripts/auth-free-release-check_test.py
git diff --check
```

新增并发用例使用可控的事务交错，覆盖领取代次、旧响应覆盖和解除保护时的新冲突。记录实际版本、执行命令、命中用例、前后断言与未覆盖范围。按项目规则单独评估更广验证。

## 发布观察和回退

- 实施前在临时库验证旧配置、空进度、损坏进度及历史永久回执。用合成旧队列验证升级、重复启动和降级，特别检查旧程序重新保存设置时未知字段是否丢失。
- 后续发布只读观察自动停止数、误移出负例、未决写入、冲突事件、同步时间、工作进程状态与两页差异。诊断按固定码汇总。发布、重启、恢复和验收均不得依赖真人账号或解除保护的手动步骤。
- 出现无证据移出、停止任务重开、错误解除或历史倒退时停止推进，保持相关写入隔离。回退使用验证过能识别停止标记和未决任务的配套版本。旧程序会忽略新字段时维持只读，保留数据库和关联证据，禁止覆盖历史、批量撤销或补发。
