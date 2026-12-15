# OpenAI 自动登录工具

## 项目定位

KKAI_AUTH 是我的个人编程学习与技术研究项目，仅用于非商业学习。我希望以这个项目为长期练习，在 AI 的协助下持续理解和改进代码，积累软件设计、调试、测试和维护经验。

学习中会用到 Go、Web 开发、OAuth、凭据保护和错误处理。涉及第三方服务时，遵守服务规则和授权范围。AI 协作方式见 [AGENTS.md](AGENTS.md)。

## 当前线上：指纹、首次 Free 重登与管理员登录（2026-11-20）

sys1 已发布 `20261120T151449Z-admin-first-free`，访问 `https://auth.kkrich.ltd` 使用单管理员原生登录页。指纹默认“仅设备”且可选；仅新账号首次成功为 Free 时最多额外重登 3 次。管理员为 `admin`，账密保存在本机受保护且 Git 忽略的 `data/sys1-admin-login-20261120.txt`，没有退出或密码重置功能。生产 `OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json`，后续发布使用 `--auth-mode session`。

候选/正式 OAuth、运行时和公网表单登录通过；指纹四选项及默认值已在真实页面核验。原默认出口 207 已停用，本次 OAuth 使用显式直连，未修改出口或 Sub2 绑定。旧版及一致性备份保留；禁止自动回滚，回退无应用认证的旧版前必须先恢复网关 Basic Auth。最新运行状态、精确验证命令、剩余验证边界见[本轮发布记录](docs/sys1-admin-first-free-release-20261120.md)与[实施记录](docs/fingerprint-first-login-admin-implementation-20261120.md)。全仓完整套件未运行，未提交/推送源码。


## 历史发布：账号生命周期（2026-11-20）

sys1 已上线 `20261120T043044Z-lifecycle`，应用提交 `17afde5`。普通历史重登仅保存 AUTH；有证据的 13 个废弃账号已清除凭据并完成原 Sub2 绑定清理。候选及正式 OAuth、服务用户浏览器、迁移与旧版读取、即时/延迟检查、登录后巡检均通过，NRestarts=0、错误聚合为 0。前版和 0600 一致性备份保留；禁止自动回滚。190 条证据不足的旧终态密文保留且禁止取密。精确命令、验证范围、回滚限制及证据见 [发布记录](docs/sys1-release-20261120.md)。全仓完整套件未运行。


## 历史发布：重导入旧代理备用与错误展示修复（2026-11-14）

sys1 已上线 `20261114T033924Z-reimport-proxy`。#780 两次重导操作在登录阶段因历史代理的 HTTPS 隧道失败而停止；先前笼统显示“代理配置无效”，并被 Sub2 缺失提示遮蔽。现在未绑定/关联缺失账号没有显式选择出口时会先探测旧代理，连接失败后尝试 sys1 IPv4；认证、证书、取消与无效配置仍保留各自门禁。账号诊断及“更多”同时显示最近持久化登录错误，失败后按钮恢复可用。

产品、后端安全、前端复审及定向检查通过。北京时间 11:48:01 最终验收：候选/正式账号 1581 OAuth 成功，正式用时 12.573 秒；active/running、NRestarts=0、登录后巡检推进、错误聚合全为 0。路由、数据库、静态 hash、0600 一致性备份及回滚版 `20261114T030748Z-reimport` 均验证通过。没有替 #780 再次登录或创建 Sub2；仍保留 remote_missing。全仓完整套件未运行，未提交/推送源码。精确命令、根因、边界与证据见 [修复记录](docs/account-management-20261113/reimport-proxy-fix-20261114.md)。


## 历史发布：Sub2 缺失账号显式重新导入（2026-11-14）

sys1 已上线 `20261114T030748Z-reimport`。账号表“更多”对仍保留 `remote_missing` 绑定的账号提供“重新登录并导入 Sub2”：用户确认一次交付参数后，系统以 `auto_deliver:false` 登录 AUTH，刷新并校验凭据版本严格增长及原 `operation_id` 未变化，再提交一次 `reimport:true` 导入。取消、登录失败、历史刷新失败、状态变化、版本未增长、旧 operation、超时未知结果都不会自动重发或创建账号。单账号参数不污染批次或平台默认值；无绑定历史记录、官方删除账号和普通 missing 导入仍不自动重建。

最终候选经产品、后端安全、前端独立复审；Node、后端/store 定向测试、Linux amd64 构建、服务用户浏览器 runtime、桌面 1200px 合成页面和 390px 页面验收通过，页面无 JavaScript 异常或横向溢出。生产真实 OAuth 使用授权验收账号 1581，`auto_deliver=false`，attempt 1594 成功，未创建 Sub2。正式切换后即时与 60 秒延迟 gate 通过：active/running、NRestarts=0、health/ready/socket 正常，公网未认证 401，巡检推进，错误聚合全为 0；备份 `/var/lib/openai-login/backups/accounts-before-20261114T030748Z-reimport.db` 完整性为 ok、权限 0600。

截图中的 AUTH #780 / Sub2 #17075 仍为 `remote_missing`，本轮未触发重建。完整方案、参数契约、浏览器验证和限制见 [重新导入记录](docs/account-management-20261113/reimport-20261114.md)。本轮完整测试套件未运行。

## 历史发布：暂停账号操作与 TOTP 修复（2026-11-14）

sys1 已上线 `20261114T021850Z-paused-actions`，经后端、前端与产品独立复审。自动暂停不再隐藏重登录/恢复入口，“更多”展开区域可用；每次显式操作只执行一轮，单次意图在登录开始前持久化，失败或重启不会被后台重放。新版 TOTP 文案漏识别已修复，Sub2 缺失和身份/分组/调度保护保留。

AUTH 1579、1580 已各一次真实登录成功，沿用原任务 1304、1305 写回原 Sub2 17353、17352；均 active 且有效可调度，没有新建账号。北京时间 10:24:45 最终验收通过，登录后的巡检推进、错误聚合全为 0，active/running、NRestarts=0、数据库/入口/静态资源正常；257 个已删除关联仍阻断。

前版 `20261113T163828Z-account-management`、一致性备份和运行环境完整保留，未自动回滚。隔离凭据副本和上传目录已清理。定向 Go/race/Node/浏览器/vet、候选与正式业务验收通过；全仓完整套件未运行，未提交/推送源码。精确命令、限制与脱敏证据见 [本轮修复和发布记录](docs/account-management-20261113/paused-actions-20261114.md)。

## 历史发布：账号管理与删除保护（2026-11-14 00:55）

sys1 已部署 `20261113T163828Z-account-management`，前一版 `20261113T104100Z-ipv4-fallback` 与一致性备份保留。文档经产品、后端安全、前端审查，代码完成后再次交叉复审；首个候选的真实 TOTP 页面遗漏已拦截并修复，最终候选与正式 OAuth 均成功。

邮箱/手机验证及密码/TOTP 错误停止自动重试并显示具体原因；详情可按字段查看密码与 TOTP 密钥，账号表保留名称前缀并支持套餐筛选。可信 Sub2 缺失持久化 `remote_missing`，停止旧检测、恢复、交付与修复；官方删号仍走独立清理。线上确认 257 个缺失关联、活跃恢复 0；77 个现有关联有可信自定义名称，另 2 个状态未知继续保守处理。

北京时间 00:55:57 最终验收：active/running、NRestarts=0，health/ready/socket 与实际路由正常；真实正式 OAuth 12.467 秒，未触发交付；登录后巡检继续，发布窗口固定错误聚合全为 0。凭据单字段接口、无秘密的普通详情、跨站 403、公网未认证 401 均通过，回滚运行环境与备份完整。临时候选凭据副本及上传目录已清理，操作脚本与验收证据归档。定向测试通过，全仓完整套件未运行；未提交/推送源码。精确命令、结果、限制及脱敏证据见 [实施与发布记录](docs/account-management-20261113/implementation.md)。

自动登录 OpenAI 账号并生成 sub2api 可导入的 JSON 格式。

> 新对话请先读取 `DOCS_INDEX.md`、`NEW_CHAT_CONTEXT.md` 和 `SYS1_DEPLOYMENT.md`。当前 sys1 已部署 `openai-login.service`；服务健康不等于真实 OAuth 或账号恢复链路验收通过。

## 历史发布：认证页面超时复活修复（2026-11-01 11:52 北京时间）

sys1 当前 `20261101T031600Z-auth-page-timeout`；前一版 `20261031T204209Z-recovery-fix` 保留，未回滚。三个角色审查方案、第四角色复审实现后完成：页面等待超时进入自动退避，真正页面结构错误/明确认证拒绝保持人工处理；父级总超时保留页面原因，不能绕过预算。同任务总失败次数到 3 时，仍报页面等待超时则转人工，不无限重试。无 schema/依赖变更，未提交/推送代码。

只将通过任务/凭据版本/绑定/更新时间校验的 AUTH #842 task654 重新纳入原重试流程。11:49:30 登录成功（attempt1103），11:49:33 任务完成；11:51:42 确认 Sub2 17133 active、schedulable=true，出口仍 route199。AUTH #317 已失败25轮，未释放。首轮延迟复检按原策略在12:19:33进行，当前尚未到期。候选、运行环境、兼容、即时/60秒延迟验收和真实#842恢复通过；服务健康、巡检推进、发布窗口错误聚合0。定向race/vet及脚本测试通过，全量未运行。方案、完整验证命令与证据见 [AUTH_PAGE_TIMEOUT_FIX_20261101.md](AUTH_PAGE_TIMEOUT_FIX_20261101.md)。

## 历史发布：近 90 天账号费用（2026-11-01）

sys1 当前 `20261031T194600Z-recent-cost`，前一版 `20261031T173803Z-login-limit-fingerprint` 保留，未回滚。账号表在原额度百分比下显示近 90 天 Sub2 账号口径费用（USD），详情显示统计时间、请求数及 Token；分页独立读取，失败显示待核对或保留上次金额，真实零才显示 $0.00。官方 deleted 账号远端清理后保留安全展示记录和可信费用关联，清空登录凭据及旧后台任务；手动清理仍删除本地行。无 schema 变更，未修改 Sub2，未提交/推送代码。

2026-11-01 03:52 北京时间延迟验收通过：active、NRestarts=0、health/ready/socket、有效 AUTH 路由及公网未认证 401 正常，发布窗口错误聚合为 0；巡检推进至 03:53:29。切换前后 8 类在途任务均为 0，备份完整。线上新接口读到近 90 天费用，包括已有 Sub2 删除记录的 AUTH 682（$366.97327228）；未触发真实账号登录或删除。定向 Go、Node、浏览器 1440/1100/390px 布局、隔离候选和前一版兼容通过，未跑全量套件。旧版已彻底清理的本地行不会自动恢复；滚动 90 天金额受 Sub2 日志保留影响，不是终身累计或官方账单。精确命令、hash 和证据见 [SYS1_DEPLOYMENT.md](SYS1_DEPLOYMENT.md) 顶部。

保留此前代理多选、复活读取 Sub2 当前出口、完全收敛指纹默认值和登录累计限额移除。不要中断运行中的批次，不得未经用户指示自动切回旧版；瞬时在途为 0 不能证明浏览器整批结束。


## 历史发布（2026-10-12）

sys1 当前运行 release `20261011T154920Z-group-empty-fix`，源码为 `41e6f6d82571afba2d24dcfea3d65e3c6102625e` + working tree，二进制 SHA-256 为 `e0c54200ae34a346faa4bd1f3859bd35d79eacf4090e18c7d64f86e7a7efa3df`，回滚为 `20261011T135659Z-group-diagnostics`。候选、即时和延迟验收通过；服务 active/running、NRestarts=0，health/ready/socket 正常，公网未认证返回 HTTP 401。备份为 `/var/lib/openai-login/backups/accounts-before-20261011T154920Z-group-empty-fix.db`，临时文件已清理。

本版本修复 Sub2 完整详情接口的 `omitempty` 空分组误判：`group_ids`、`groups`、`account_groups` 全部省略表示合法空分组 `[]`。task 318、AUTH account 561、Sub2 account 16964 已真实复核为 active、schedulable=true，`group_ids=[44,47,48]` 且 `groups` 字段读回。task 224 的旧结论仍需在当前修复版本下重新验证，尚未执行管理员修改或远端分组覆盖。

## 历史发布：浏览器与交付修复（2026-10-10）

当前 release 为 `20261010T104000Z-runtime-delivery-fix`，源码 `f2d13b2` 已推送 `origin/main`。修复 Node 复制权限导致浏览器秒失败，固化真实服务用户的 Node/driver/原生及有头、无头浏览器发布验收；无头模式可使用系统 Chrome，容器保留 bundled Chromium 回退；运行环境权限故障按持久退避自动恢复。

交付普通检测失败改为 30 秒、60 秒，再按 5 分钟起指数退避；仅作用于交付 `probe_failed` 且无 Retry-After，429 与上游等待要求保持。到期后受每 60 秒扫描和 worker 队列影响，不承诺精确 30 秒完成。账号锁忙只延后 2 秒、不计失败，避免队首阻塞；前端不再吞掉完成后的刷新，并显示重试原因及到期状态。

截图中的三条交付已有两条完成；另一条 Sub2 检测通过，但当前分组 [12,13] 与原提交 [12,44] 冲突，保持暂停并等待用户选择。此项不能通过缩短重试或绕过分组保护解决。完整发布、验证命令与证据见 [SYS1_DEPLOYMENT.md](SYS1_DEPLOYMENT.md)。以下为历史记录。

## 历史发布：后续审查整改（2026-10-10）

线上 `20261010T093908Z-lifecycle-migration-hardening`，源码 `f28a11e` 已推送。完成多目标恢复/检测/历史隔离与旧库升级、优雅停机、数据库 readiness、历史缓存、实时监控及 Docker 持久化/浏览器运行环境整改。回滚保留 `20261010T044103Z-destination-isolation`。

09:55:39 UTC 延迟验收通过：active/running、无重启、health/ready/socket 正常、公网未认证401、巡检继续、严重错误聚合0；备份与回滚就绪。定向 Go/race/vet、脚本/Compose、Node 和 Linux 构建通过；未运行全仓套件、Docker 构建/容器浏览器或手动真实 OAuth。线上部分账号仍在等待/冷却或状态暂时未知。完整证据与精确命令见 [SYS1_DEPLOYMENT.md](SYS1_DEPLOYMENT.md)。以下日期条目为历史发布记录。

## 浏览器 challenge 自动重试发布（2026-10-10）

`20261009T155200Z-challenge-retry` 已上线，源码基线为 `b6809f0`，Linux amd64 二进制 SHA-256 为 `ed2e4565641acc794c4a6057244e1832a98f2a599f098cfdc3e2c530f56b72b5`。初始导航、邮箱/密码表单和 OAuth 回调阶段遇到 Cloudflare challenge 时，当前浏览器最多等待 25 秒；验证仍未通过则按 `RetryCount`、退避和 3 分钟总超时重新创建浏览器。账号删除/停用、地区限制和普通 4xx 仍立即停止。

16:04:39 UTC 切换后即时健康、静态资源、Unix socket 和数据库完整性通过；16:06:16 UTC 延迟验收确认服务 `active/running`、`NRestarts=0`、自动恢复首轮巡检推进、启动后 panic/fatal/数据库锁/存储/监听/OAuth 401/403/5xx 聚合为 0。回滚保留 `20261009T054200Z-recovery-final`，发布前备份为 `/var/lib/openai-login/backups/accounts-before-20261009T155200Z-challenge-retry.db`。本轮未手动触发真实 OAuth。

## 八项审查修复（2026-10-09 13:44:42 上海时间）

最终 release `20261009T054200Z-recovery-final`，来自已推送 `origin/main` 的 `53bde86`。修复恢复并发覆盖、临时登录失败重试、Sub2 字符串 401、重启暂停归属、交付熔断、失效分组纠正、重复开始和资料修复轮询。复现已保留为正式回归测试；远端身份标记、人工暂停、凭据版本与导入幂等保护保留。

13:46:24 延迟验收通过：active/running、NRestarts=0、巡检推进、路由与静态 hash 一致，启动以来错误聚合为零。数据库备份及回滚 `20261009T053050Z-recovery-delivery-races` 就绪。受影响测试、race、Node 和 vet 通过；未运行仓库完整套件，未手动触发真实 OAuth 或生产故障。精确命令、验收窗口与限制见 [部署记录](SYS1_DEPLOYMENT.md)。

## 账号交付参数与自动续跑

- 批量登录采用紧凑双栏布局，桌面端开始按钮固定在卡片底部，表单与结果独立滚动；手机端自然单列。登录并发位于批量输入区，HTTP 代理和处理模式位于“网络与处理方式”折叠区。
- 开始自动交付或手动导入 Sub2 时会弹出交付参数框，填写号商和截止时间；新建 Sub2 账号命名为 `号商 | 截止时间 | 邮箱`。号商和截止时间会随本批及重试保存，也可以保存为平台默认；已有 Sub2 账号保留原名。
- 批量登录和历史账号导入可以选择 Sub2 的 OpenAI 分组、优先级和并发；“保存为平台默认”保存在服务器，后续批次复用。每批参数独立冻结，重试不会套用后来修改的默认值。
- 所选参数仅用于新建账号。已经存在的 Sub2 账号保留分组、优先级和并发；新建账号通过 Sub2 检测后才加入所选分组并启用。导入已受理/创建已确认不等于交付完成。
- 恢复或交付成功后可用，后台在完成后约 30 秒、30 分钟再次实际检查 Sub2；到期后若恢复队列繁忙仍需排队；临时错误自动退避，明确凭据失效按自动恢复开关重新处理。复检不增加复活次数。
- 历史账号可“修改资料并继续”：只填写需要改变的密码、TOTP、代理，空白保留；需要清除 TOTP/代理时勾选对应选项。保存后服务端持续处理，关闭页面不影响；不解除在 Sub2 中的人工暂停或禁用。
- 导入创建结果不确定时按原来源标记核对，不盲目重发创建；持续 15 分钟仍查不到时进入“需要处理”，可使用“重新核对”。
- sys1 默认代理已移除，登录代理留空即使用服务器 IPv4 直连；填写 `direct` 也可明确选择直连。检测页面默认选择 IPv4。`direct` 不能同时填写前置代理。2026-10-08 已用历史账号完成默认 IPv4 真实 OAuth，耗时 7.22 秒并取得 AT/RT；长期成功率尚未验证，详见 [sys1 OAuth 出口诊断](SYS1_IPV4_OAUTH_DIAGNOSIS.md)。

## ⚠️ 重要警告

**本工具仅供技术研究和学习使用！**

- ❌ 违反 OpenAI 服务条款
- ❌ 存在账号被封禁的风险
- ❌ 所有风险由使用者自行承担
- ❌ 不建议用于生产环境

**使用本工具即表示你已了解并接受上述风险！**

## 功能特性

- ✅ 自动登录 OpenAI（支持 2FA）
- ✅ 提取 access_token 和 refresh_token
- ✅ 生成 sub2api 标准导入格式
- ✅ 支持批量处理多个账号
- ✅ 批量登录结果导入 Sub2 时等待并展示每个任务的终态
- ✅ 自动重试机制
- ✅ 独立浏览器会话与登录超时控制
- ✅ 支持代理配置

## 安装

### 1. 安装依赖

需要 Go 1.24+、Node.js 20+ 和 Google Chrome。下面的脚本安装与项目依赖匹配的 Playwright driver；运行时使用已安装的 Google Chrome。

```bash
# 进入桌面项目目录
cd /Users/tokk/Desktop/KKAI_AUTH

# 安装 Go 依赖
go mod download

# 安装与当前 Go 依赖匹配的 Playwright driver（使用本机 Google Chrome）
./install-browser.sh
```

### 2. 编译

```bash
# 编译 CLI 兼容二进制
mkdir -p bin
go build -o bin/openai-login cmd/main.go

# 编译当前 Web 服务
go build -o bin/openai-login-web ./cmd/server

# 或者使用 Makefile
make build
```

## 使用方法

### Mac 网页版

在本工具目录运行 `./start-local.sh`，打开 `http://127.0.0.1:8080`。
账号框每行填写 `email---password---totp_secret` 或 `email----password----totp_secret`，命令行账号文件也支持两种格式。默认逐个处理账号；可切换为并发处理，或调整为 1–10 个并发。确认单账号稳定后再提高并发。

- 只使用本机 Clash：HTTP 代理填 `http://127.0.0.1:7897`。
- 使用带用户名密码的 HTTP 节点：HTTP 代理填 `http://user:password@proxy.example.com:8080`。
- 本机无法直接连接该节点时，程序会在检测到连接被重置且 Clash `127.0.0.1:7897` 可用时自动中转；最终出口仍是前一栏的节点。

登录完成会自动确认 Codex 授权，并返回 access token 和 refresh token。成功后可点击“导出结果”，也可从批量登录结果直接导入 Sub2。批量登录结果导入会轮询已受理任务，直到显示成功、失败或仍在队列中的终态摘要，不把“已受理”误报为“已完成”。
需要重新编译时，先在旧服务终端按 Ctrl+C，再运行 `./start-local.sh`；不要同时启动两个占用 8080 端口的服务。

网页端会把账号状态和每次登录尝试保存到本地 `data/accounts.db`。密码、TOTP、代理凭据和 OAuth token 使用独立的 AES-GCM 密钥加密保存；历史接口和页面只展示邮箱、状态、错误摘要、次数和时间。刷新页面后可在“账号表”（原“账号历史”）中按邮箱或账号 ID 搜索、筛选、排序、分页、查看脱敏详情，也可以通过统一勾选批量复活、导入或删除。桌面按 AUTH 登录、Sub2 调度、交付/恢复和最近成功时间分列，窄屏显示账号摘要；详情显示 Sub2 同步时间、调度原因及检测/恢复进度。可调度、需处理和处理中按各项条件独立统计，不把 AUTH 登录成功当成 Sub2 可调度。全选覆盖当前页所有状态，翻页或筛选后保留选择，并提示不在当前页的已选数量；可一键清空。复活与导入只处理符合条件的账号，跳过项或失败项保留选中。批量删除需确认数量，只清理 AUTH 本地记录和凭据，不删除已导入 Sub2 的账号；正在登录、导入中或导入待核对的记录会保留并提示原因。输入账号会先检查格式、邮箱、密码长度和重复项；存在错误或重复时不会开始处理。明确判定为官方删除的账号，在远端清理完成后保留本地展示记录和费用查询关联，同时清除密码、TOTP、代理凭据及 OAuth token；可手动“清理记录”。停用或普通 403 维持原有处理。

可用 `-history-db`、`-history-key` 或环境变量 `OPENAI_LOGIN_DB`、`OPENAI_LOGIN_KEY` 指定稳定的数据目录。线上服务应把它们指向服务用户可写、release 目录之外的路径，例如 `/var/lib/openai-login/data/accounts.db` 和 `/var/lib/openai-login/data/accounts.key`。

认证成功的历史账号可以在页面中导入到 Sub2，并选择分组、优先级、并发、号商和截止时间。启用此功能前，在 AUTH 服务进程环境中设置 `SUB2API_BASE_URL`（Sub2 站点根地址）和 `SUB2API_ADMIN_API_KEY`（Sub2 管理员 API Key）；可选的 `AUTH_INSTANCE_ID` 用于区分多个 AUTH 实例。管理密钥只由后端读取，浏览器提交本地账号 ID 和交付参数。导入和恢复任务调用 Sub2 现有管理接口，不要求修改 Sub2 源码。新建 Sub2 账号名称使用 `号商 | 截止时间 | 邮箱`；名称不会替代来源标记或身份核对。

账号历史刷新时读取 Sub2 当前状态；可见页面在任务进行中每 5 秒更新，自动恢复开启且空闲时每 60 秒更新，关闭且空闲时每 5 分钟更新。没有导入绑定时，按 Sub2 凭据中的邮箱精确匹配，并核对已有的 ChatGPT 账号 ID；唯一匹配后保存本地关联，支持从其他工具导入、使用自定义名称的账号，不会重复创建 Sub2 账号或改变其分组。匹配歧义、身份冲突和网络异常显示具体原因；只有已关联账号明确返回 404 才显示已删除。状态同步保留 Sub2 原始 `schedulable` 与 `effective_schedulable` 字段，并显示当前实际可调度性；未来的限流窗口、上游过载窗口和临时暂停截止时间/原因也会在历史行中展示。

开启历史页的“自动检测恢复”后，后端立即巡检，此后每 60 秒读取 Sub2 状态，关闭页面后仍继续。对仍在池中且未人工暂停的账号，只有 AUTH 当前检测确认 HTTP 401、令牌过期、凭据失效或本地缺少令牌后，才直接调用 AUTH 重新登录、写回原 Sub2 账号、验证并恢复调度，不走 Refresh Token 优先路径。Sub2 `status=error` 或 `schedulable=false` 本身不会证明 401；AUTH 检测的 401 来自 AUTH 本地凭据，和 Sub2 自身凭据/调度状态是两条独立证据。即使 Sub2 显示正常，也会保留“本地凭据失效待处理”并允许恢复；正常、禁用、已删除、状态未知和人工暂停的账号不会仅凭 Sub2 状态恢复。页面显示巡检时间、结果摘要、检测和恢复进度。开关保存到 SQLite，重启后保留；尚未保存时才使用 `AUTH_AUTO_RECOVERY` 启动默认值（默认关闭）。

历史账号旁的“检测并恢复”可手动启动同一流程，无需先开启自动恢复；已有可继续的任务显示“继续恢复”。“重新登录”仅更新 AUTH 本地凭据，不写回 Sub2。成功交付或恢复不会进入 30 分钟失败冷却；新的当前凭据失效可以正常触发自动恢复。自动巡检复用检测冷却和任务去重；临时网络、429 和 5xx 等按原因自动退避，保存新凭据后优先续跑检测和启用，新凭据被明确拒绝才重新登录；取消失败次数的硬性停止。Sub2 的异常状态本身不能证明 401，AUTH 检测正常时不会强行重新登录；异常加暂停的原因仍依赖 Sub2 状态，不能完全区分人工暂停与自动暂停。

AUTH 默认只监听 `127.0.0.1`。如果通过反向代理或 `-bind` 暴露到其他网络，必须在网关层为 `/api/history`、`/api/sub2/import*` 和 `/api/account-recovery*` 增加管理认证；CORS 不是访问控制，不能把管理 API Key 放进网页代码。

### 自动交付与需要处理

批量登录在确认 Sub2 已配置后默认勾选“登录成功后自动交付 Sub2”，可关闭并记住本机选择。本批次及重试沿用开始时的选择。成功凭据和交付任务在同一事务保存；页面关闭或服务重启后，交付仍由后台继续。已有绑定更新原账号，新账号走现有导入；完成身份核对、Sub2 检测和调度启用才显示“交付完成”。交付不计入复活次数。

历史页的“需要处理”按账号合并提醒；临时故障显示下一次自动重试时间，不重复报警。账号停用、资料缺失、绑定冲突、管理密钥拒绝等列出处理原因；解决交付问题后可在“更多”里重新登录并交付。明确人工暂停保留；暂停请求超时且缺少可归属检查点时需要核对。导入 POST 的结果不确定时，后台自动按原来源标记核对，不盲目重发创建请求；未查到结果不代表已经交付成功。

### sys1 网页版

公网入口为 `https://auth.kkrich.ltd`，使用平台入口用户名和密码进入。当前默认使用 sys1 IPv4，历史账号已实测完整 OAuth 成功；历史上也遇到过 Cloudflare `403 cf-mitigated: challenge`，不承诺所有账号永久免验证。需要指定节点时，展开“网络与处理方式”，在 HTTP 代理输入框填写节点地址。开始处理前会按邮箱自动去重，重复账号只执行第一条。线上服务、release、回滚和验收记录见 `SYS1_DEPLOYMENT.md`。

当前线上 release 为 `20261029T082510Z-usage-sync`，代码来源 `HEAD + working tree`；二进制 SHA-256 `7044744c346705772e5a92f7c11b3a724fec9b6249f632adecfe7235d13e9970`，回滚为 `20261029T080922Z-account-status-usage`。完整验收见 [SYS1_DEPLOYMENT.md](SYS1_DEPLOYMENT.md)。

sys1 的部署方式是独立运行本工具、Google Chrome 和 Xvfb。Xvfb 提供虚拟显示环境，让服务器运行有头 Chrome；无需打开公开管理端口，也无需安装桌面环境。该工具独立于 Sub2API 服务。

在 Mac 的本工具目录运行：

```bash
./open-sys1.sh
```

保持终端开启，然后在 Mac 浏览器访问 `http://127.0.0.1:18082`。页面和 API 通过 SSH 隧道连接 sys1；Chrome 登录流程在 sys1 上执行。使用完毕可在终端按 Ctrl+C 关闭隧道。

页面可以留空代理，让 Chrome 和 token 交换使用 sys1 的 IPv4 出口，现已实测完整登录成功。如需其他出口，可填写一个能从 sys1 访问的 HTTP 代理地址；`127.0.0.1` 指 sys1 本身，不是 Mac 上的 Clash。

服务器默认认证代理已清空；历史账号自己保存的代理仍优先，填写 `direct` 可明确选择 IPv4 直连。

本地启动脚本默认使用实际 Chrome 的原生 User-Agent 和 Client Hints；如需复现实验性的 Mac 兼容配置，可显式传入 `-browser-compat=true`。该配置只影响新建浏览器会话，不改变代理地址或账号数据。

每次登录均新建独立 Chrome 和 Playwright `BrowserContext`（无痕上下文），账号之间不共享 Cookie 或本地存储，结束后关闭会话，不持久化 Cookie。无痕上下文支持并发隔离，但 Linux 与 Mac 的浏览器环境和网络出口仍可能不同，不能据此保证两端登录结果相同。

### 网页版并发、超时与错误处理

- 并发模式默认 1 个账号，页面允许 1–10；后端通过 `-max-concurrent` 提供跨页面共享的硬上限，页面会从 `/health` 读取并自动遵守。确认稳定后再提高服务端上限；满额时返回 HTTP `429` 和 `Retry-After: 5`。
- 单个账号默认有 3 分钟总超时，覆盖浏览器操作、重试等待、代理回退和 token 交换；超过总期限后取消操作并清理浏览器，API 返回 HTTP `504`。
- 捕获到 OpenAI 认证请求的 HTTP 错误后，普通 `402`、`403` 等非 `429` 的 `4xx` 按失败结束，API 保留对应状态码。`429`、`5xx` 和浏览器 challenge 可重试，默认最多重试 2 次，且仍受总超时约束；challenge 每次先给当前浏览器最多 25 秒完成验证，未通过才重新创建浏览器尝试。
- 账号登录不再按客户端 IP 限制累计请求次数；新登录、SSE 登录和历史重登统一只受同时登录数量限制。

### 实时进度、代理测试与失败重试

- 每个账号实时显示当前步骤、步骤耗时和总耗时；失败时显示错误阶段、HTTP 状态和错误码。进度通过 SSE 推送，关闭页面会取消当前请求并清理浏览器。
- 收到明确的账号删除/停用业务码或认证页提示时，显示“账号已删除”“账号已停用”或“账号已删除或停用”，并停止自动重试。保留上游业务码和实际 HTTP 状态；普通 403 不代表账号被删。页面提示没有 HTTP 失败状态时不会编造状态码，`account_unavailable` 是工具对明确页面提示使用的本地分类码。
- 登录成功表示取得 OAuth token，不等于已验证后续模型调用权限。账号检测可手动发起，也可由已开启的自动恢复针对 Sub2 异常账号触发；勾选“登录成功后自动交付 Sub2”会在成功登录后由 Sub2 检测，确认可用再启用；关闭该选项时仅登录和保存。
- 失败账号旁点击“重试”可单独重试；点击“重试全部失败”只重新处理失败账号，保留成功结果。每批开始时固定当前代理设置，执行中修改输入框不会改变该批出口。
- 点击“测试代理”检查当前 HTTP 代理；代理为空时检查直连。结果显示“网络可达”只代表能够连接认证站，HTTP 403 仍可能导致实际登录失败。
- 平台并发已满时，仅当前账号等待后重试，不再因累计登录次数暂停整批。上游认证错误单独处理：429/5xx 按 Retry-After 或有界退避重试；浏览器验证先等待当前页面完成，仍失败则按相同重试次数重新启动登录。普通 4xx、地区限制、账号停用和确定性 OAuth/身份错误不会在本轮反复自动重试。默认首次加 2 次重试，代理回退共享最多 3 次尝试；CLI 的 `-retry 0` 关闭重试，进度显示第 N/2 次。后台恢复遇到普通登录 4xx 转为人工处理。
- 代理测试保留独立请求额度。每个登录请求的重试仍受 3 分钟总超时约束，并发排队时间单独计算。
- AUTH 新交付及网页/CLI 导出的账号默认使用指纹“完全收敛”（`extra.codex_fingerprint_mode=full`），独立指纹 seed 由 Sub2 生成；已有账号的指纹设置不自动覆盖。

Web 服务支持 `-max-concurrent`（1–10，默认 `1`）和 `-login-timeout`（默认 `3m`）参数。旧 `-rate-limit` 参数仍接受以兼容已有启动配置，但不再限制账号登录。监听地址默认 `127.0.0.1`；Linux 默认不自动打开管理页面。

### 账号状态检测

“账号检测”独立页面及其手动检测入口已隐藏，旧检测页链接转到账号表。后台检测服务、检测数据及自动恢复仍保留；需要人工处理的账号可在账号表使用“检测并恢复”或“继续恢复”，并在该行及详情查看进度。隐藏的旧面板和脚本作为兼容层保留，不进入标签键盘导航。

检测使用 AUTH 保存的当前 AT 发送固定 `gpt-5.6-luna` 小请求，不能代表 Sub2 当前凭据/调度状态；不会刷新共享 RT 或自动删除账号。后台按既有检测策略选择出口；隐藏页面不改变服务器检测和恢复流程。

页面分别显示正常、实际 HTTP 401、访问令牌过期、限流/额度、模型权限、代理/网络错误等。AT 在本地已经明确过期时不发模型请求；重新登录更换凭据后，上次结论标记过时。HTTP 200 还需完整模型完成事件，才会显示正常。

检测在后台执行，关闭或刷新页面不会终止。检测 API 的取消能力保留，已完成结果不会因取消而删除；请求已发到上游时，取消不保证没有用量。独立检测批次的操作面板目前不在日常页面展示。

实施及验证记录见 [ACCOUNT_STATUS_CHECK_IMPLEMENTATION.md](ACCOUNT_STATUS_CHECK_IMPLEMENTATION.md)。

账号表“使用额度”同时显示近 90 天美元消耗，保留原有 5h/7d 百分比；详情展示统计时间。金额使用 Sub2 账号统计口径（USD），并非官方账单。页面按当前页查询，服务端最多缓存 5 分钟；读取失败显示待核对，有旧值则保留并标记。官方删号后只要 Sub2 的使用日志仍在，就能按原 Sub2 ID 查询；旧版本已彻底清理的本地行不自动恢复，滚动 90 天统计不代表终身总额。

## CLI 兼容参考

下面的账号文件和 CLI 参数仍可用于本地兼容流程，但当前推荐入口是上面的 Web 版：本地使用 `./start-local.sh`，sys1 使用 `./open-sys1.sh`。CLI 示例不能代表 sys1 的线上端口、release 或当前登录验收状态。

### 1. 准备账号文件

创建 `accounts.txt` 文件，每行一个账号，支持 3 个或 4 个短横线分隔，格式：

```
email----password----totp_secret
```

示例：

```txt
# 这是注释
user1@example.com----Password123----ABCD1234EFGH5678
user2@example.com----SecurePass456----IJKL9012MNOP3456
```

### 2. 运行工具

**基础用法：**

```bash
./openai-login -input accounts.txt -output sub2api-accounts.json
```

**完整参数：**

```bash
./openai-login \
  -input accounts.txt \              # 输入文件
  -output sub2api-accounts.json \    # 输出文件
  -headless=true \                   # 无头模式
  -proxy http://127.0.0.1:7890 \     # 代理（可选）
  -retry 2 \                         # 重试次数
  -delay-min 5 \                     # 最小延时（秒）
  -delay-max 10 \                    # 最大延时（秒）
  -timeout 60                        # 单步骤超时时间（秒），仍受总超时约束
```

**调试模式（显示浏览器）：**

```bash
./openai-login -input accounts.txt -headless=false
```

### 3. 导入到 sub2api

**方法 1：通过管理后台**

1. 登录 sub2api 管理后台
2. 进入"账号管理"页面
3. 点击"导入"按钮
4. 选择生成的 JSON 文件

**方法 2：通过 API**

```bash
curl -X POST http://your-sub2api:8080/api/v1/admin/accounts/import \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer YOUR_TOKEN" \
  -d @sub2api-accounts.json
```

## 输出格式

生成的 JSON 文件格式示例：

下面的密码、TOTP 和 token 只是占位符。真实凭据不要写入文档、日志或未加密文件。

```json
{
  "type": "sub2api-data",
  "version": 1,
  "exported_at": "2026-10-01T15:30:00Z",
  "proxies": [],
  "accounts": [
    {
      "name": "示例号商 | 2026-12-31 | user@example.com",
      "platform": "openai",
      "type": "oauth",
      "credentials": {
        "access_token": "eyJhbGc...",
        "refresh_token": "rt.1.AAA...",
        "chatgpt_account_id": "31aea8ba-...",
        "organization_id": "org-...",
        "expires_at": 1791624659,
        "expires_in": 863925,
        "plan_type": "business"
      },
      "extra": {
        "email": "user@example.com",
        "display_name": "示例号商 | 2026-12-31 | user@example.com",
        "openai_passthrough": false,
        "recovery": {
          "email": "user@example.com",
          "login_password": "<redacted>",
          "totp_secret": "<redacted>",
          "credential_line": "user@example.com----<redacted>----<redacted>"
        }
      },
      "concurrency": 100,
      "priority": 1,
      "rate_multiplier": 1,
      "auto_pause_on_expired": true,
      "plan_type": "business",
      "expires_at": 1793443200
    }
  ]
}
```

## 常见问题

### 1. 登录失败

**可能原因：**
- CAPTCHA 验证
- IP 被限制
- 密码或 2FA 错误
- 网络问题

**解决方法：**
- 使用代理（住宅代理最佳）
- 减少并发和增加延时
- 检查账号凭据是否正确
- 使用 `-headless=false` 查看浏览器窗口

### 2. TOTP 验证码错误

**可能原因：**
- 密钥格式错误
- 系统时间不准确

**解决方法：**
- 确保密钥格式正确（Base32，无空格）
- 同步系统时间：`ntpdate -u time.apple.com`

### 3. 触发 Cloudflare

**一般排查：**
- 使用代理
- 增加延时间隔
- 降低并发数
- 使用住宅 IP

**当前 sys1 实测：**

`auth.openai.com/oauth/authorize` 可能在输入邮箱前返回 HTTP `403`，并带有 `cf-mitigated: challenge`。这不代表密码错误或账号已删除；当前版本会给浏览器最多 25 秒完成验证，未通过则按配置的重试次数重新创建浏览器。重试仍不能保证通过时，记录出口、浏览器启动参数和授权响应后继续排查。详见 `SYS1_DEPLOYMENT.md`。

### 4. Playwright 安装失败

```bash
# 在本工具目录安装与项目依赖匹配的 driver
./install-browser.sh
```

运行时还需要 Google Chrome。服务器采用有头模式时，同时需要可用的 Xvfb 显示环境。不要另装其他版本的 Playwright driver，否则可能与本项目的 Go 依赖不匹配。

## 安全建议

1. **不要在服务器上存储明文密码**
2. **立即修改已暴露的凭据**
3. **使用独立的 OpenAI 账号（不要用主账号）**
4. **定期轮换 Token**
5. **使用加密存储凭据**

## 开发

```bash
# 定向测试（按变更范围选择；不要把旧文档中的全仓库测试当作默认步骤）
go test ./internal/login ./cmd/server ./internal/store ./cmd -count=1 -timeout=90s

# 格式化代码
gofmt -w .

# 构建
make build

# 清理
make clean
```

## 许可证

本工具仅供学习研究使用，使用本工具产生的任何后果由使用者自行承担。

## 免责声明

- 本工具违反 OpenAI 服务条款
- 可能导致账号被封禁
- 作者不承担任何法律责任
- 使用即表示接受所有风险

---

**再次提醒：仅供技术研究，风险自负！**
