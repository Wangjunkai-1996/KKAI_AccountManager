# 验收、代码审查与发布

本轮验收对应生图批量登录运行页和 API。测试用虚构账号、临时 SQLite、可控制时间和生图管理 HTTP 替身，沿管理页的真实入口组织。设计稿用模拟数据作为视觉基准。

## 关键验收矩阵

| 场景 | 操作及期望 | 验证层 |
| --- | --- | --- |
| 01 登记及长批次 | 保持第 2 次提交在途。第 1 行从排队、网页登录更新到验收或等待重试，即使剩余行仍在登记。只读查询持续单飞，写请求由原提交队列控制 | Node、浏览器 |
| 02 网页步骤 | 选第 37 行。已完成和进行中的子步骤来自登录进度事件。只有保存事务成功才显示「登录成功」。模拟纯回调 complete 和保存失败，页面均保持无登录成功结论 | Go、浏览器 |
| 03 首次挑战 | 选第 38 行。默认约 60 秒，更长的 `Retry-After` 生效。展示第 1 次安全验证和绝对时间。倒计时归零显示等待调度，前端发送 0 次重试写入。后端确认下一次执行才切换 | Go、Node、浏览器 |
| 04 二次挑战及移除 | 选第 32 行。两个有去重证据的同操作挑战触发本地清密和退役。首次可见「正在移出」。只用精确永久移除且已生效的目标回执显示「已移出」。错操作、错修订、旧回执及普通 404 均保持待确认。验证无 Sub2 远端清理授权 | Go、浏览器 |
| 05 结果组合 | 第 35 行同时显示登录成功和等待额度。覆盖正额度、零额度、未知额度、暂缓使用、登录成功但验收失败、已确认原操作后来被替代、复用原绑定或跟踪已有任务。每行只有一个批次分类。对已接入、明确失败和已停止再模拟短暂查询失败，终态计数不应回落 | Go、Node、浏览器 |
| 06 轮询异常和恢复 | 模拟查询中断、过期快照、错误身份、响应迟到、找不到原回执、未知枚举、旧服务器、401/403 和重启。离线保留上次有效结论及时间。同会话刷新使用原请求键。旧 claim 和旧响应无法覆盖新状态 | Go、Node、浏览器 |
| 07 主动停止和其他动作 | 停止后未发项标停止，正在发送的项继续查原键，已受理项继续执行。自动重试或永久退役无人工重试入口，其他动作服从 `retry_allowed`、`required_action` 和现有修订。复测资料编辑、查看生图供应、Codex / Sub2 和生图 JSON v1 导出 | Go、Node、浏览器 |
| 08 数据最小化 | 用可识别的虚构凭据和带 HTML 的伪造字段。敏感值只在输入、提交及后台既有加密凭据路径中流转。检查网络回执、时间线 DOM、日志、会话存储、技术信息、截图和导出的实际内容。外部字符串以文本方式显示 | Go、Node、浏览器 |
| 09 规模与可访问性 | 820 行夹具汇总为 820，基线已结束 107。全批跟踪时每轮最多 9 组，每组最多 100 键，桌面页显示 8 个账号。筛选和分页无额外写入，详情和焦点不随查询跳转。键盘可选行、操作返回，读屏识别列名与状态 | Node、浏览器 |
| 10 数据兼容与事务 | 旧库加列保持数据可读，重复迁移不变。读取坏的可选进度只降级该区块。覆盖账号资料修改、任务替代、并发受理、中断恢复、目标重复回执和原任务证据留存 | Go、隔离回退 |

## 视觉对照

1. 以[仓库中的设计基准](design-reference.html)和真实页面并排。实际页面使用同样的脱敏夹具，锁定北京时间 `2026-12-12 17:52:00`、Chrome、DPR 1 和相同系统字体。等待重试用快照余时 `00:38`。输出桌面 `1440×970`、手机 `390×844` 和关键状态截图，至少另取登录中、已废弃和登录成功等待额度。
2. 在桌面记录页边距、双栏间距、详情宽度、标题及进度区域对齐、八行密度和时间线起点。尺寸以[前端规格](frontend.md)为基准。相同环境下，关键布局实测可对照 ±4 px。原型把各状态样例集中在首屏。真实页面保留源行号顺序，使用搜索定位第 37、38、32、35 行对照详情。全局产品导航、样例排序和真实长文案导致的差异随并排截图记录。
3. 检查 1100、880 和 580 px 断点两侧、360 px 窄屏和 200% 缩放。在空批次、空搜索、长邮箱、两行状态文案和查询错误下确认无横向溢出、遮挡及焦点丢失。普通文本对比度至少 4.5:1，大字至少 3:1。颜色与中文状态同时存在，计时更新不会逐秒触发读屏播报。
4. 提交评审时附参考与实际截图、尺寸核对和交互记录。关键页结构、章节顺序及状态层级以设计稿为准。视觉差异按具体位置和状态修正。

用已有 Impeccable launcher 对基准稿生成截图。以下命令在本目录运行，截图目录由执行者指定。

```sh
impeccable shot design-reference.html --viewport 1440x970,390x844 --full --out /tmp/kkai-auth-image-login-reference
```

## 定向执行与审查

代码开发完成后从仓库根目录执行。建议把新测试放进既有测试文件并沿用对应命名前缀。每个正则按实际改动缩小或补充。Go 命令的 `-timeout` 限定测试进程，执行前按本机编译缓存评估总时间。

```sh
node --test cmd/server/image-batch-login.test.cjs cmd/server/client.test.cjs
go test ./internal/login -run '^(TestProgress|TestWithProgress)' -count=1 -timeout=30s
go test ./internal/store -run '^(TestImageBatchLogin|TestImageDirect|TestImageOperationHistory|TestImageLoginRejectionRetiresCurrentAccount|TestRetireImageLoginAccount)' -count=1 -timeout=45s
go test ./cmd/server -run '^(TestImageBatchLogin|TestImageDirect|TestImageSupplyLoginFallsBackBeforeOneBrowserAttempt|TestImageSupplyRecoversLostReceiptAfterRestart)' -count=1 -timeout=45s
git diff --check
```

调整生图共享状态标签时加 `node --test cmd/server/free-image-supply.test.cjs cmd/server/image-supply-quota.test.cjs`。涉及回退脚本时运行 `python3 -B -m unittest discover -s scripts -p 'auth_image_rollback_test.py'`。浏览器验证使用真实 AUTH 页面和同一份固定回执数据，记录可复现的运行命令。当前文档为 L0，实际开发存在 SQLite 增量和并发边界，按 L3 制订验证范围。全量或预计超过五分钟、耗时未知的验证遵守仓库现有授权规则。

代码评审核对四项交付证据。状态映射和计数来自同一套规则。查询以请求键和版本认领原操作。业务终态在原事务内保存。严格字段校验、键盘访问和隐私边界通过回归。评审结论按失败场景和证据定位到文件或用例。常用依据为 [Node 测试](../../cmd/server/image-batch-login.test.cjs)、[HTTP 测试](../../cmd/server/image_batch_login_test.go)、[存储测试](../../internal/store/image_batch_login_test.go) 和[原回执测试](../../internal/store/image_task_history_test.go)。

## 本地验收记录

- 定向 Node 和三组 Go 检查通过，含倒计时归零、相同快照重复返回、浏览器完成后凭据保存失败、旧库重复迁移、可选进度损坏和精确的永久移出回执。
- Chrome 通过复现脚本打开实际管理页，使用固定北京时间和虚构回执。在 820 行登记时挂住第 114 次请求，前序账号继续刷新。停止后按原编号核对在途请求。恢复 820 个已保存编号时分 9 组读取。页面每次渲染 8 行。
- 桌面实测左右页边距 40 px、两栏间距 16 px、详情宽度 382 px。390 px 手机页面分别截取总览和详情。360 px 和三个断点两侧无页面横向溢出。运行页沿用 AUTH 导航和源行号排序，登记在途时汇总多一条进行中记录。
- 本次覆盖本地代码与模拟回执。发布前仍需验证真实上版二进制、隔离候选、回退流程及获授权的真实账号。浏览器实测范围为 Chrome。全量套件未执行。

## 独立复审记录

- 查询中断时，保留最后核实的重试时间和快照提示。待移出账号保持每 5 秒查询。恢复已结束批次时，所选账号的详细时间线在下一次 5 秒查询补齐。同一操作和修订已经确认的永久移出结论不会因暂缺证据而回退。
- 被替代的原任务收到对应的迟到接收回执时，补记交付的首次确认时间。验收结论和当前绑定保持各自的证据。错操作、错修订和普通 404 均无法确认移出。带既有 Sub2 绑定的测试证明二次安全验证清退不会授予 Sub2 删除授权。
- Chrome 浏览器复验覆盖 820 条模拟账号、键盘选行与返回焦点、空搜索、长邮箱、断网、桌面和窄屏表头的无障碍树。按 200% 缩放对应的 CSS 视口检查布局。抽测 8 处正常文本对比度，最低 8.5:1。实际读屏软件未验收。

以下复审命令均通过。浏览器脚本保存在当次会话的预览目录，从仓库根目录执行。

```sh
node --test cmd/server/image-batch-login.test.cjs
node --check cmd/server/image-batch-login.js
go test ./internal/store -run '^(TestImageBatchLoginRetainsLateDeliveryAcceptance|TestImageBatchLoginQuotaUnknownRuntime|TestImageOperationHistoryArchivesSupersededReceipts|TestImageOperationHistoryKeepsActiveProofDuringReplacement)$' -count=1 -timeout=30s
go test ./internal/store -run '^(TestImageLoginRejectionRetiresCurrentAccount|TestRetireImageLoginAccount|TestImageDirectTargetTerminalChecksInstalledIdentityAndRevision|TestImageDirectTerminalRequiresCurrentInputWithoutOrdinaryHistory|TestImageDirectMigrationAndLegacyTasks|TestImageBatchLoginMalformedOptionalProgress)$' -count=1 -timeout=30s
go test ./internal/login -run '^(TestWebImageTerminalEvidence|TestWebImageTerminalMFA403)$' -count=1 -timeout=30s
go test ./cmd/server -run '^TestImageDirectChallengeRetry$' -count=1 -timeout=40s
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
KKAI_PLAYWRIGHT=/Users/tokk/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright node /Users/tokk/.codex/visualizations/2026/12/12/01a2696f-cffd-7640-b662-e4b333d5ef66/verify-implemented.cjs
KKAI_PLAYWRIGHT=/Users/tokk/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright node /Users/tokk/.codex/visualizations/2026/12/12/01a2696f-cffd-7640-b662-e4b333d5ef66/verify-accessibility.cjs
git diff --check
```

## AUTH 发布交接

发布沿独立 AUTH 的隔离候选及 systemd 切换流程。以上业务测试用模拟账号和目标。真实账号验收按该次发布授权与既有流程安排。

- 候选使用隔离库及管理目标。核对旧库兼容、候选和实际前版的浏览器运行时、静态资源清单、管理员边界及回退演练。有新增外链时将资源加进现有嵌入、认证路由和发布资源清单，使用 `python3 -B scripts/auth-free-release-check.py --print-asset-manifest` 核对。
- 正式切换前核对在途登录、交付及未确认写，停止服务后再核对。保留 SQLite 一致性备份、密钥和实际前版。数据库与密钥备份沿用 0600 保护。
- 切换后核对 `current`、当前进程二进制、健康与就绪、入口 socket、有效路由、管理员边界及资源哈希。完成即时和至少一轮巡检后的延迟复核，记录服务重启数、独立巡检、对账、错误聚合、回退准备和验收缺口。
- 发现发布异常时保留现场证据。取得明确回退指示后按既有受保护流程复核在途，核对实际前版可读性与写入边界并保留业务库。

发布依据为 [SYS1 部署手册](../../SYS1_DEPLOYMENT.md)、[隔离候选脚本](../../scripts/auth-stage-release.py)、[正式验收脚本](../../scripts/auth-deploy-release.py) 和 [生图受保护回退记录](../evidence/20261130T143549Z-image-batch-login/rollback.md)。
