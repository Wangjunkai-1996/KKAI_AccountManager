# 生图批量登录本地实施记录

2026-11-30 完成 AUTH 本地实现。当前批量页可选择「生图项目」，逐行受理账号，后台执行网页登录、交付及精确操作验收。普通 OAuth 成功历史为零、没有 Sub2 绑定的新账号可以正常处理。目标沿用现有管理协议，本轮没有修改 `chatgpt-web-image` 源码。

## 实际功能

- 两个 POST 接口复用管理员会话及同源边界，严格解析 JSON、限制 32 KiB，拒绝重复/未知字段、空值与非整数版本。受理写入主档、绑定、任务和无密回执后返回；查询只读同一 SQLite 快照，每次最多 100 键。
- `direct_image` 来源不依赖普通登录资格；绑定建立后来源不随重复提交变更。请求摘要使用库密钥派生的独立 HMAC；传输重放保持原请求键，业务重试比较原操作与当前控制修订。
- 实际资料变化递增输入修订，未派发的旧资料任务失效。已派发且结果未知的任务保留只读核对，禁止重发过期资料；替代操作可独立推进。旧操作验收结果和当前目标额度分别展示。
- 自动供应关闭仍允许明确手动处理；配置、存储和登录熔断阻止普通批量操作。只有熔断期间显式登记的单号诊断带 `breaker_trial`，成功回执还需核对当前熔断窗口。
- 资料维护明确选择 `sub2/image/none`，生图资料和后续任务同事务保存，两个消费者按目标隔离。可信浏览器终态允许零普通版本；已安装目标终态核对个人身份、工作区和管理/凭据修订。
- 页面支持按原键恢复、停止继续提交、查回、失败重试、资料修复、无密导出，隐藏生图模式不适用的普通交付控件。供应目录展示来源、当前任务及资料维护入口。普通 Free 覆盖按账号交集计数，包含已验收的零额度；全池分项单独显示。
- 发布工具纳入新资源 hash、只读查询探针、回执白名单和全池/覆盖统计校验，等待中的生图资料修复只报告，实际运行或未确认写入继续阻断切换。候选和兼容进程继续使用净化环境与隔离副本。

## T01–T18 本地证据

| 用例 | 实际验证入口 | 已证明内容 |
| --- | --- | --- |
| T01 | `cmd/server/TestImageBatchLoginFreshAccountEndToEnd` | 正常管理员 POST → worker → 目标接收 → 精确验收；Web 登录与目标 PUT 各一次，普通历史和 Sub2 任务均为零 |
| T02 | `cmd/server/TestImageDirectValidationOutcomes` | 正额度、零额度安装，未知额度验收失败；本地查询不访问目标 |
| T03 | `internal/store/TestImageBatchLoginConcurrentReceipts` | 同键/异键并发、账号所有权竞争、一个有效登录意图 |
| T04 | `internal/store/TestImageBatchLoginExistingBindingControls` | 关联已在池/在途账号，暂停、移除和终态限制 |
| T05 | `internal/store/TestImageBatchLoginCredentialConflict`、前端测试 | 同键异载荷冲突、旧资料不覆盖、空 TOTP 沿用、显式编辑 |
| T06 | `internal/store/TestImageDirectInputRevisionAndOrdinaryObservation`、`TestImageDirectConfirmedWorkspacePlanConflict` | 旧输入失效，其他工作区观察隔离，同一已确认个人工作区冲突只登记一次目标暂停 |
| T07 | `cmd/server/TestImageDirectSupersededUnknownWrite`、既有 `TestImageSupplyRecoversLostReceiptAfterRestart` | channel 控制迟到 PUT；新暂停独立生效、旧 PUT 被版本拒绝；丢响应重启点查恢复 |
| T08 | `cmd/server/TestImageDirectPauseDuringValidation`、前端停止测试 | 待验收时暂停/移除，各自结算；停止仅阻止未发送行 |
| T09 | `internal/store/TestImageDirectReauthorizationDeduplicates` | 直登当前凭据失效只登记一次自动恢复 |
| T10 | `cmd/server/TestImageDirectReviewDoesNotCreateOrdinaryLogin` | 实时目标观察和后台复核扫描均不派生普通 OAuth 复核 |
| T11 | `internal/store/TestImageDirectTerminalRequiresCurrentInputWithoutOrdinaryHistory`、`TestImageDirectTargetTerminalChecksInstalledIdentityAndRevision` | 两类零普通版本终态、错身份/工作区、迟到版本、可信端点及目标屏障 |
| T12 | `internal/store/TestImageBatchLoginPauseAndTrialBoundaries` | 自动转手动保留原操作、系统暂停、旧回执不清熔断、精确诊断解除 |
| T13 | `internal/store/TestImageDirectCredentialRepairTargetsAndLateReceipt`、`cmd/server/TestImageDirectCredentialPatchUsesOnlySelectedService` | 重启后按修复任务结算，旧回执不消费新修复、双用途按目标续跑、服务依赖隔离 |
| T14 | `internal/store/TestImageDirectMigrationAndLegacyTasks` 及受影响原功能回归 | 旧 schema 重复打开、旧普通来源/零输入任务、诊断默认值及约束 |
| T15 | `internal/store/TestImageDirectOverviewAndReceiptHistory`、前端供应测试 | 来源交集、零额度覆盖、旧操作结果与当前额度、无密导出 |
| T16 | `cmd/server/TestImageBatchLoginHTTPBoundary` | 会话/同源、媒体类型、请求大小/重复键/空值、只读查询顺序、读库故障及脱敏 |
| T17 | `internal/store/TestImageBatchLoginRetryPreconditions`、前端回放/重试测试 | 原键原回执、新键比较两项版本、过期重试失败 |
| T18 | `internal/store/TestImageDirectRollbackCredentialRevision` | 模拟旧写入不显式更新输入版本，SQLite 触发器仍阻止旧任务重派；不代表实际回退二进制已验证 |

## 定向命令

命令均在本地运行，不连接生产。全仓完整测试套件未运行。Go 用例带显式超时，Node 测试只选四个相关脚本。

| 验证 | 最终结果 |
| --- | --- |
| 存储新增与直接依赖回归 | 通过，3.368 秒 |
| HTTP、worker 与直接依赖回归 | 通过，2.427 秒 |
| T03/T13 存储 race | 通过，2.863 秒 |
| T07 迟到交付 race | 通过，3.096 秒 |
| T03/T06 输入竞态 race | 通过，2.581 秒 |
| 前端四文件 | 18 项通过 |
| 三个发布工具离线测试 | 全部通过 |
| 差异空白与修改的 Go 文件格式 | 通过，无输出 |

```sh
go test ./internal/store -run '^Test(ImageBatchLogin|ImageDirect|LoginCredentialsRevision|ImageOperationHistory|ImageSupply|ImageAuthInvalidEvidenceScope|ImageAccountReview|RetireImageLoginAccount|LifecycleTerminalCredentialConvergence|CredentialRepair|RecoveryLeaseExcludesNormalLoginAndDelete|DeleteAccountByIDConcurrentWork)' -count=1 -timeout=60s
go test ./cmd/server -run '^Test(ImageBatchLogin|ImageDirect|ImageSupply|FirstFreeLogin|CredentialRepair|HistoryCredentialPatchValidationAndSecrets|RunWithHistoryRejectsSameEmailWhileActive|AdminLoginAndSessionBoundary|FreeAccountAPIReadOnly)' -count=1 -timeout=60s
go test -race ./internal/store -run '^(TestImageBatchLoginConcurrentReceipts|TestImageDirectCredentialRepairTargetsAndLateReceipt)$' -count=1 -timeout=90s
go test -race ./cmd/server -run '^TestImageDirectSupersededUnknownWrite$' -count=1 -timeout=90s
go test -race -timeout 2m ./internal/store -run '^(TestImageBatchLoginConcurrentReceipts|TestImageDirectInputRevisionAndOrdinaryObservation)$' -count=1
go test ./internal/store -run '^(TestCredentialsAreEncryptedAndRoundTrip|TestAttemptHistoryBusySuccessAndFailure)$' -count=1 -timeout=45s
node --test cmd/server/client.test.cjs cmd/server/image-batch-login.test.cjs cmd/server/free-image-supply.test.cjs cmd/server/image-supply-quota.test.cjs
python3 -B scripts/auth-free-release-check_test.py
python3 -B -c 'import subprocess,sys; sys.exit(subprocess.run([sys.executable,"-B",sys.argv[1]],timeout=60).returncode)' scripts/auth-stage-release_test.py
python3 -B -c 'import subprocess,sys; sys.exit(subprocess.run([sys.executable,"-B",sys.argv[1]],timeout=60).returncode)' scripts/auth-deploy-release_test.py
git diff --check -- cmd/server internal/store scripts
```

直接依赖回归中遇到两个旧夹具与现有生命周期规则不一致：`TestAttemptHistoryBusySuccessAndFailure` 和 `TestCredentialRepairRecoveryHandoffIsAtomicAndNotReplayed` 使用不可重试的密码拒绝，却期望账号仍可恢复。已在独立 HEAD 副本复现原失败，仅把两处夹具改为可重试的临时故障，保留原断言目的，产品退役逻辑未改变；相关回归现已通过。

目标现有协议的五项定向测试也已通过（5 passed，17 deselected；仅已有 httpx 测试依赖的弃用提示）：

```sh
cd /Users/tokk/Documents/Codex/chatgpt-web-image
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m pytest -q -p no:cacheprovider tests/test_http_managed.py -k 'receipt_replay_does_not_roll_back_rotated_credentials or missing_quota_is_distinct_from_verified_zero or free_default_account_allows_omitted_structure or terminal_from_old_active_drain_requires_trusted_personal_endpoint or private_api_remains_readable_without_digest'
```

浏览器使用已安装的 Chromium/Chrome 和本地合成 HTTP 服务，实际加载 `index.html` 与全部页面脚本。1440×900 和 390×844 检查通过：键盘目标切换、逐行生图受理、停止、重载后原键查回、资料弹窗及焦点恢复、无水平溢出和无页面脚本异常。输入资料未写入 sessionStorage。

## 发布与验证边界

用户随后授权提交、推送、上线。2026-11-30 已发布 `20261130T143549Z-image-batch-login`，候选/实际旧程序/正式浏览器运行环境、即时及延迟验收通过，详见[发布记录](../evidence/20261130T143549Z-image-batch-login/release-result.md)。完整测试套件仍未运行。

T18 已补充实际旧二进制对迁移副本的行为演练：显式屏障冻结直登账号与任务，旧版生图集成关闭，直登写入被拒绝而普通资料更新成功且输入修订递增；屏障解除后新版可重新打开。仅支持[明确降级回滚](../evidence/20261130T143549Z-image-batch-login/rollback.md)，不能直接恢复旧版全部生产配置。

用户明确选择上线后自行验收真实账号，本轮没有真实 OAuth、新号接入或出图样本。发布完成与真实业务验收保留这一边界。角色规格中的设计描述以本记录及发布证据为准。
