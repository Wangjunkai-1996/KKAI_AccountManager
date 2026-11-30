# 批量登录页与生图供应界面开发说明

> 2026-11-30 状态更新：本地代码与定向联调已完成，详见[实施记录](implementation.md)。下文保留设计规格和验收要求；真实登录、出图、发布与实际回退构建尚未验收。

本文面向 AUTH 管理页面开发与验收人员。以下「拟新增」的控件、行为和用例均待实现。管理员使用已有管理会话，选择「生图项目」、粘贴多行账号并点击一次「开始生图登录」。页面逐行提交，后台逐号执行，最终以生图项目验收回执显示结果。[总方案](../image-batch-login-plan-20261130.md)

## 1. 现有代码与改动入口

| 文件与现有入口 | 前端改动 |
| --- | --- |
| `index.html` 的 `#panel-login`、`#accountsInput`、`#accountPreflight`、`#statusGrid`、`#startBtn`、`#stopBtn` | 在输入框之前新增原生单选组「登录目标」，默认 Codex / Sub2。沿用同一个输入框、结果区域与开始／停止按钮。生图模式显示处理说明和相应统计项。 |
| `client.js` 的 `analyzeAccountInput`、`renderAccountPreflight`、`startBtn` 点击监听 | 共用三列格式校验及重复邮箱检测。在 `prepareDeliveryBatch`、`chooseDeliveryOptions` 之前按冻结的目标分派。Codex / Sub2 继续调用 `runAccounts`，生图进入拟新增的单行受理流程。 |
| `processAccount`、`loginAccount`、`renderStatus`、`updateStats`、`retryFailedBtn`、`exportBtn` 点击监听 | 普通路径的 SSE、令牌复制、Sub2 导出与交付保留原入口。生图以独立回执集合渲染同一结果区域，按行归属分派重试、停止、查询和导出。切换目标时刷新结果 DOM 的 `dataset.signature` 和 `statusRows` 缓存，防止同一行号复用另一目标的按钮。 |
| `free-image-supply.js` 的 `drawOverview`、`statusLabel`、`taskDetails`、`accountContent`、`renderRows`、`loadList` | 显示供应来源、当前可用性和对应原因，保留桌面／手机共用的行内容。新批量页与供应列表共用生图状态解释。 |
| `client.js` 的 `openCredentialsEditor`、`credentialsForm` 提交、`closeCredentialsEditor`、`repairStatusText` | 给资料编辑器传入发起目标及绑定快照，显示此次保存的后续用途，识别生图资料修复进度。保留既有手动清除 TOTP、取消、关闭与焦点恢复。 |

实际页面由 Go 内嵌的 `index.html` 和 `/api/client.js` 提供。若将生图状态与轮询提取为拟新增 `image-batch-login.js`，同步在 `main.go` 登记 embed 与静态路由，并在页面加载依赖后初始化。通过正式管理页入口验收。[页面](../../cmd/server/index.html) · [普通批量与资料编辑器](../../cmd/server/client.js) · [生图供应界面](../../cmd/server/free-image-supply.js) · [页面与静态路由](../../cmd/server/main.go)

## 2. 输入、提交和停止

1. 每行使用现有的三列语法，支持三连字符与四连字符分隔，密码沿用现有输入约束，TOTP 列可留空。预检忽略空行和注释，继续显示错误行号与重复邮箱。输入有错或有重复时让管理员修正后开始。新批次的密码和 TOTP 仅在当前页面供本次提交使用。旧号的空 TOTP 表示沿用已保存资料。
2. 点击开始后立即防双击，冻结当前目标与输入快照。生图模式隐藏 Sub2 参数、自动交付、导入 Sub2、普通令牌导出以及并发／顺序控件，提示「后台逐个登录，完成后自动接入生图」。逐行提交完成后即可查看另一目标。返回时显示原行进度。
3. 使用同源 `adminFetch`。每行首次提交携带 `request_key`、`email`、`password`、`totp_secret`，目标为 `POST /api/image-supply/login-requests`。沿用 32 KiB 请求体上限，行号留在前端。页面顺序等待每行的受理 HTTP 结果，随即提交下一行。目标验收独立在后台推进。单行格式、资料或资格冲突显示在本行，其余行继续。
4. 「停止继续提交」关闭本页派发循环。尚未送往网络的行进入「已取消提交」。发出后尚无响应的行标记「待核对」。已受理的行继续读回执。未发出的行可按首次提交恢复，网络结果未知的行先查原键。生图停止按钮不得请求暂停或移除绑定。
5. 登记返回已知的配置／系统暂停或存储 503 时停止派发其余行，保留已提交行供核对。`admin_auth_required` 交现有 `adminFetch` 会话过期处理，停止派发与轮询。重新登录后先查询已保存的请求键。未知的网络结果始终保留原行和原键。[已有会话处理与预检](../../cmd/server/client.js) · [现有 worker](../../cmd/server/image_supply.go)

## 3. 每一行的请求、重放与重试

受理成功的响应壳为 `{ "success": true, "replayed": false, "receipt": {...} }`。行数据读取 `receipt`，本次是否重放读取顶层 `replayed`。错误响应读取固定 `code`、中文 `message` 与可选的 `request_key`、`account_id`、`current`。只在提供有效安全快照时用 `current` 更新对应行。[共享契约](contract.md)

| 所见事实 | 页面行为 |
| --- | --- |
| `202 accepted` | 显示「已受理」与操作标识，加入定期查询。 |
| `200 already_bound`、`already_running` | 显示「已在生图池」或「已有任务处理中」，关联同一操作。每一行仅计一次，关联不计作本次新登录。 |
| 开关关闭时显式手动提交，原自动任务只被该开关阻塞 | 后台可把原操作转为手动。页面跟踪原操作，保留原有退避，显示实际进度。不得为此开启全局自动供应或补发 `resume`。账号人工暂停、移除及系统熔断均遵照服务端回执。 |
| `409 account_busy` | 本行显示「账号正在处理，稍后核对」。遵守短 `Retry-After` 再查原键，按受理结果关联或用相同键及输入重放。锁忙不计一次登录失败，不推断另一个任务已接手。 |
| POST 超时、断流或响应结构无法确认 | 先查询原键。查询成功且对应项为 `found=false`、`receipt=null` 只表示查询当时没有记录。界面允许同键、相同输入重放。查询失败或 503 保留「待核对」，保留上次观测与时间。 |
| 自己的原请求得到 `replayed=true` | 采用原始 `disposition` 和原操作，并合并更新的结果、绑定及关系字段。 |
| 登录已经明确失败、服务端仍允许重试、操作仍为当前 | 点击「重试」生成一枚新键，提交原回执的 `operation_id` 作为 `expected_operation_id`，上次读取的 `control_revision` 作为 `expected_revision`。两个比较字段成组提交，同一次点击到响应期间复用新键。收到 409 `version_changed` 后展示当前安全状态，结束此次提交。 |
| 409 `request_key_conflict`、`credentials_review_required`、`action_conflict` | 分别显示原键冲突待核对、资料维护、或原绑定管理动作。避免把同键异载荷自动转换为另一笔操作。 |
| 400 `invalid_request`、413 `request_too_large`、415 `unsupported_media_type` | 标出该行请求错误。处理输入或请求格式后建立新的受理意图。 |
| 401 `admin_auth_required`、403 同源拒绝 | 停止继续提交，分别提示重新登录管理会话或页面请求被拒绝。 |
| 405 `method_not_allowed`、410 `account_terminal` | 显示固定请求错误或官方终态／人工退役。 |
| 503 `image_supply_paused`、`not_configured`、`image_supply_unavailable` | 停止后续提交。恢复后查原请求，只有查询成功才更新行状态。 |

批量页新重试只在原操作仍为当前且 `retry_allowed=true` 时启用。`image_actions` 决定供应管理页的绑定动作。`required_action` 的 `none`、`edit_credentials`、`review_identity`、`review_plan`、`view_supply`、`repair_configuration` 分别表示无需操作、编辑资料、核对身份、核对套餐、查看供应、检查管理配置。遇到未知枚举显示待核对，禁用相关写操作。等待自动重试／待验收时显示进度。本次操作若已被较新操作替代，展示两次操作的关联，旧行不能对较新绑定执行批量重试。普通批量页的 `canRetryLogin` 只适用于原登录模式。[已有任务动作与回执](../../internal/store/image_supply.go)

### 恢复已提交行

- 发送前以 `image-login-` 前缀和规范小写 UUIDv4 生成请求键并先写入当前标签页的 `sessionStorage`。使用独立存储项，白名单只保留请求键、目标、原行位置、已返回的账号／操作标识及该次重试的两个比较字段。现有 `auth-free-image-supply-pending` 保存供应管理动作，仍归原页面。输入框、完整响应和请求体不序列化。浏览器拒绝会话存储时，页面提示仅能在本页跟踪。受理后的长期结果可从「生图供应」查询。[既有无密会话存储方式](../../cmd/server/free-image-supply.js)
- 页面重载先按原目标和行号恢复占位行，查询原键。成功取回标识后可用账号 ID 定位。查询当时尚无记录且本页没有输入时，保留原键并要求重新输入对应行的相同资料。若能确认原操作未开始，尚未提交的其他行通过重新粘贴恢复。恢复视图不自动发送登录请求。
- 按 `POST /api/image-supply/login-requests/query` 的 `request_keys` 批量查询，每组 1–100 个唯一合法键，空集合跳过查询。响应读取顶层 `success`、`as_of`、`items`。各项按请求顺序返回，用 `items[].request_key` 关联行，`found=true` 读取 `receipt`。整组读取失败时保留该组原结果。页面可见且存在在途或待核对行时约每 5 秒刷新，空闲按既有供应列表的 60 秒周期。隐藏时停止，重新可见时立即核对。每次只允许一轮查询，切换目标、新批次或新重试建立后忽略迟到的旧响应。部分页失败时保留其余页结果，对失败部分显示最后更新时间。

## 4. 接入结果与当前可用性

每行固定展示「本次操作」与「当前账号状态」两项。受理、已取得令牌、待交付、目标已接受待验收均属处理中，仅服务端已验证的安装结果才能显示「接入完成」。`operation_outcome` 使用 `unknown`、`installed`、`paused`、`removed`、`validation_failed`、`superseded_unconfirmed`。原操作显示对应 `operation_id`、`managed_revision`、`operation_reason`、`operation_observed_at`。任务进度使用拟新增 DTO 字段 `task_phase`、`task_reason`，结合 `task_state` 解读。原任务 `phase=login` 时区分排队、运行中、退避和需处理。`apply` 表示等待交付／交付中，`verify` 表示正在核对目标是否接收或完成验收，旧来源的 `review` 显示待复核。只有目标确实已接收才写「已接收，待验收」。未到目标即失败时展示原任务的安全 `task_reason`，未知原因归一为固定提示，历史无证据显示「原因未记录」。当前的 `image_tasks.reason` 保存操作意图，`SettleImageTask` 把故障原因写入当前绑定。实现 DTO 需保存或读取归属于该操作的诊断，再按固定码映射。旧操作的原因不能来自较新绑定。若 `relation=superseded`，有 `superseded_by_operation_id` 时列出替代操作号，保留原操作的真实结果。例如，原操作已安装且后续操作已暂停时，分别展示「本次已接入」「当前已暂停」。

当前账号状态使用目标快照的 `binding_operation_id`、`binding_state`、`observation_kind`、`observation_code` 及该快照的额度和 `checked_at`。尚无目标快照时按已知进度显示待验收或处理中。若本地 `binding_managed_revision` 已领先目标 `accepted_revision`，显示「新意图待目标确认」和已有快照时间，避免仅凭版本差推断新意图类型或已生效。快照过期使用 `stale` 提示。账号此前操作的结果与当前余额分别归属各自操作。若显示历史项，余额区域标注「当前账号」，历史结果不复制余额。新绑定尚在验收、身份不一致或首次额度未知，显示待核验／需处理和服务端原因。目标暂时无法核查时保留上一次确认时间并提示状态可能过期。

| 当前绑定的证据 | 中文显示与计数 |
| --- | --- |
| `ready`、已知正额度 | 「可生图」，显示余量和检查时间。 |
| `quota_wait`、确证零额度 | 「已接入，等待额度」，有重置时间才展示。 |
| `quota_wait`、当前观察为限流或网络退避 | 「暂缓使用」，展示该观察原因。仅在有 `next_retry_at` 时另附任务下次重试时间，额度未知显示「未知」。同时存在零余额和临时错误时分别写出余额与当前退避原因。 |
| 初次额度未知、无明确可用证据 | 「待核验」或「需处理」，依服务端结果选择，`null` 额度保持未知。 |
| 原操作已替代、旧结果未明 | 「原操作已被替代，结果待核对」，另列当前绑定状态、操作号。只读核对。 |

本批行统计按同一行的最新展示分类，合计等于输入行数。重复点击、查询重放和原操作被替代不增加行数。「关联原任务」「已在池」可用短文案区分。`exportBtn` 导出专用白名单结果，包括邮箱（已知时）、账号和操作标识、原操作结果、当前状态及原因、当前额度和检查时间。生图行的内存对象和原始 API 响应均不能直接成为导出载荷。[既有普通导出与计数](../../cmd/server/client.js) · [现有生图额度展示](../../cmd/server/image-supply-quota.js)

## 5. 资料修复与供应列表

`openCredentialsEditor(id, trigger, localAccount)` 目前把传入本地账号等价为 `auto_continue=false`。已有账号表入口默认普通续跑。扩展调用上下文，让来源页在打开弹窗时固定账号 ID、触发按钮、续跑目标与绑定前提，并在 `credentialsSave` 旁说明本次选择。PATCH 仍到 `/api/history/{id}/credentials`。从生图当前失败绑定进入选择「保存并继续生图」，使用 `continuation_target=image`，成组提交 `expected_image_operation_id`（当前可操作的原任务号）及 `expected_image_revision`（绑定的 `control_revision`）。Sub2 入口沿用 `sub2`，纯保存为 `none`。双用途账号按此次显式目标续跑。已有账号尚无绑定且提交因资料冲突被拒时，先用 `continuation_target=none` 保存，再从本页首次提交。新入口按目标提交，避免同时发出矛盾的 `auto_continue`。表单只传修改字段，留空代表沿用，显式勾选清除 TOTP 才传 `clear_totp`。

资料与生图续跑在后端原子登记时，成功响应后仅刷新绑定／修复结果，避免在页面再发一次新登录。显示 `image_waiting_receipt` 和 `image_queued` 的进度，现有 `historyRepairs`、`repairStatusText` 和活动任务刷新判断一并补齐。仅保存资料后要重登，由相应入口按最新状态重新受理。关闭编辑器要清空临时字段与所选来源，焦点回到触发项。[现有资料表单](../../cmd/server/index.html) · [编辑、PATCH 和历史状态](../../cmd/server/client.js) · [旧本地账号编辑入口](../../cmd/server/free-accounts.js)

「查看生图供应」沿用 `#free-accounts`。带行上下文时将账号 ID（可回退为已知邮箱）交给 `#imageSupplySearch`，重置页码并触发列表查询。账号行显示「普通 Free 供应」或「生图直登」，没有普通成功历史的主账号显示「尚未进行 Codex 登录」。`drawOverview` 读取服务端的全量统计。生图池总数与可用额度包含两种来源，普通 Free 覆盖按候选账号 ID 与已验收绑定求交，按来源分项。已经直登入池、后来普通 OAuth 也确认 Free 的账号计入已覆盖。分页行数或当前搜索返回的行数均不能当作覆盖率的分母。[供应目录与搜索](../../cmd/server/free-image-supply.js) · [当前概览存储逻辑](../../internal/store/image_supply.go)

## 6. 可访问性与定向验证

使用带 `legend` 的原生目标单选组，保证 Tab 进入、方向键切换、Space 选择。提交期间冻结选择时仍保留可读的当前目标。沿用 `#accountPreflight` 的 `aria-live=polite`。提交、暂停、需核对等有意义的转变使用文字反馈。轮询时按行更新，焦点、滚动位置和屏幕阅读器当前阅读行保持稳定。桌面沿用输入／结果双栏。窄屏依现有响应断点堆叠，长邮箱、操作号、错误原因可换行，统计自动换行，按钮始终可操作。弹窗沿用现有标题关联、Esc 和焦点恢复。

| 实施后验证范围 | 夹具与判定 |
| --- | --- |
| 正常入口与已有普通登录回归 | 扩展现有 `client.test.cjs` 的真实 HTML ID、假 DOM 与 HTTP 请求记录。两个目标分别启动、重复行拦截、空 TOTP 可用、切换时原控件恢复。生图启动只调用生图登记接口。 |
| 生图回执与恢复 | 拟新增 `cmd/server/image-batch-login.test.cjs`，采用 Node、假 `adminFetch`、可控计时器与内存 sessionStorage。覆盖双击、已有绑定／在途、锁忙、自动任务转手动、停止时请求未发／未知／已受理、401、系统 503、查询项 `found=false`、重载、传输同键与业务重试新键及两项比较字段。断言在途超 100 项会拆页，迟到结果不会覆盖新意图。 |
| 显示与数据边界 | 同一夹具断言 `login/apply/verify/review` 进度、登录失败但无目标观察时的原因、历史缺诊断和未知固定码。覆盖正额度、零、未知、限流、暂缓、首次待验收、原已安装后暂停／原未确认被替代。核对 `binding_operation_id` 与当前额度归属、合计与导出字段。用测试标记值确认 DOM 结果、导出、日志与会话存储不会带出登录秘密。 |
| 旧目录与资料修复 | 扩展现有 `free-image-supply.test.cjs` 验证筛选分页、交集口径展示、来源和列表状态。沿用 `image-supply-quota.test.cjs` 的零／未知及桌面手机布局用例。扩展 `client.test.cjs` 的资料编辑器夹具，验证三个续跑目标、只清除显式选中的字段、修复后无重复登记、弹窗焦点与选择重置。 |
| 页面排版 | 桌面及手机视口各实查一次，键盘完成目标选择、启动／停止、恢复未确认项、打开并关闭资料弹窗。现有 `history-ui-fixture.cjs` 是本地历史页视觉夹具，只接受 GET。若用它做交互预览，需先为生图静态资源与模拟回执补上夹具路由。 |

拟在实现及测试文件落地后运行 `node --test cmd/server/image-batch-login.test.cjs cmd/server/client.test.cjs cmd/server/free-image-supply.test.cjs cmd/server/image-supply-quota.test.cjs`。本次交付为开发文档，以上功能和用例待实现。[普通页交互夹具](../../cmd/server/client.test.cjs) · [供应页测试](../../cmd/server/free-image-supply.test.cjs) · [额度展示测试](../../cmd/server/image-supply-quota.test.cjs) · [本地视觉夹具](../../cmd/server/history-ui-fixture.cjs)
