# 需处理：批量重试登录复核

## 验收行为

- 在“需处理”勾选账号后，一次点击“批量重试登录”，复用 AUTH 顺序重登；无需逐账号点击重新登录。
- 确认框可以保留各自原绑定，或为本批账号指定同一个可用 HTTP 代理出口。选择新出口时，先更新原 Sub2 账号并核对，再用同一代理登录。再次选择已经绑定的相同单出口，不要求 Sub2 增加版本。
- 仅“需处理”的批量重试遇到邮箱验证码时直接跳过并继续，不自动取码、不等待手填。普通登录、普通 AUTH 批量重登及单账号重登仍保留手动验证码。
- 确认框新增 Sub2 分组选择，默认保留各自原分组。指定分组后，目标分组只对本次成功登录的交付生效，凭据探测通过后替换原账号分组，并回读核验。跳过或登录失败不改分组。
- 登录结果交给现有交付任务，固定原绑定、原 Sub2 ID 和凭据版本，`allow_create=false`。更新原账号凭据、探测成功、恢复调度，再读取原账号当前状态；只有核对通过才计入“恢复成功”。
- 失败、待核对、跳过分别统计。单账号失败或连接中断不阻塞后续账号；结果不确定时不自动重放登录请求。

## 本次发现并修复

1. 出口失败及任务中的邮箱验证码阻塞可能被重试资格条件拦住，不能再次选 IP 重登。
2. 异常结束可能残留验证码输入表单、旧输入和提交按钮状态。
3. 超时、网络断开、SSE 无最终结果结束被归类为失败，现归为待核对。
4. 出口更新需要检查回读版本、单一主出口、原并发配置和代理地址；失败分类需保留，便于人工刷新后重试。
5. Sub2 对未变化的出口配置不增加版本。选择相同单出口时跳过无效写入，避免误报。

## 本地验证

以下命令在仓库根目录执行。本地验证使用模拟服务；没有通过这些测试触发真实账号登录或真实 Sub2 写入。生产发布结果另见 SYS1_DEPLOYMENT.md。

```sh
node --check cmd/server/client.js
node cmd/server/client.test.cjs
git diff --check
```

前端离线测试覆盖选择、取消、原绑定校验、队列串行、重复点击、手动验证码、选中出口的请求字段、成功/失败/待核对/跳过统计，以及已有 AUTH 登录行为。

```sh
go test ./cmd/server -run '^Test(HistorySelectedEgress|HistoryEgressRequestRequiresBinding|HistoryLoginReauthorizationUsesOriginalBinding|ManualEmailCodeBindsStreamSessionAndAcceptsOnce|AccountDeliveryExistingBindingUsesSavedLoginWithAutoRecoveryOff|HistoryDeliveryRejectsStaleBindingBeforeLogin)$' -count=1 -timeout 60s
go test ./cmd/server -run '^TestHistorySelectedEgressManualCodeDelivery$' -count=1 -timeout 30s
go test ./cmd/server -run '^TestHistorySelectedEgress' -count=1 -timeout 30s
```

最后一条在出口校验修正后执行，覆盖全部新增出口用例及后端串联用例。串联用例使用真实本地存储、手动验证码接口和现有交付/恢复 worker，模拟 OAuth 结果和远端 Sub2；断言新凭据只写回原 ID、探测先于恢复调度、不二次登录、不创建远端账号。最初一次串联断言误读凭据字段层级，修正测试后通过。

```sh
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
```

该浏览器用例加载实际 HTML/client.js，调用本地模拟 HTTP/SSE 服务，屏蔽外部网络。验证两账号顺序批量重试：全部成功、首账号需要邮箱验证码、首账号其他失败、首账号连接中断四种场景；确认所选 IP/分组/原账号 ID 请求字段、验证码直接跳过及后续账号自动继续。若本地已安装 Playwright，可省略模块路径；浏览器路径按本机安装位置配置。

## 当前边界与待验收项

- 批次执行依赖当前网页保持打开；没有新增跨刷新续跑队列。已持久化的交付任务沿用现有后台机制。
- 新 IP 会先写入原 Sub2 账号；即使随后登录失败也保留新绑定。所选单出口替换原出口池，并保留每出口并发数，确认框已有说明。
- 选择器仅支持能由 AUTH 使用的 HTTP 代理出口；直连和 VM2 托管出口不在此处修改。
- 验证的是使用同一配置代理，不代表能够控制代理供应商动态改变公网出口的行为。
- 真实 OAuth 页面及账号完整业务恢复仍由用户验收。浏览器和 Go 串联分别模拟外部边界，并非真实线上端到端验收。

## 邮箱跳过与指定分组专项验证

```sh
go test ./cmd/server ./internal/login ./internal/store -run '^Test(HistorySelectedEgress|HistoryEgressRequestRequiresBinding|WithoutEmailVerification|ManualEmailCode|DeliveryOptionsPreserveGroups|AccountDeliveryExistingBinding|HistoryDeliveryRejectsStaleBinding|DeliveryOptionsDefaultsSnapshotAndGroups)' -count=1 -timeout 60s
go test ./cmd/server ./internal/store -run '^Test(BoundDeliveryGroup|HistorySelectedEgressManualCodeDelivery|DeliveryOptionsValidateForImport)' -count=1 -timeout 45s
```

上述定向检查通过，覆盖邮箱策略只作用于派生上下文、原上下文仍可手填；分组意图持久化、下次登录不沿用、不可用于创建新账号、只在探测后改组，以及分组失效、写入未确认、回读不符、身份变化、凭据探测失败时保持暂停。完整套件未运行。

## 批量入口拦截修正（2026-12-26）

生产截图暴露两个测试缺口：页面先用过期远端快照排除账号，导致最新绑定检查永远没有机会执行；HTTP 入口将固定原账号的交付选项按新建账号校验，误拒绝分组选择。现在先冻结本地原绑定，再逐账号读取最新状态后决定是否登录；固定原绑定的登录使用更新参数校验，普通新建仍保留原限制。

“跳过”仅统计本次登录返回的邮箱验证码要求。无原绑定、在途任务或绑定核对失败显示“未执行”及原因，保留原账号身份、人工暂停和并发保护。旧邮箱验证记录不等于本次遇到验证码。

新增 HTTP 入口回归模拟外部 OAuth/代理，但走实际请求解析、校验、SSE、存储和原账号交付队列；验证旧邮箱挑战不会阻止新登录，所选分组持久化、`allow_create=false`、原远端 ID 不变。前端测试补入过期缓存，浏览器模拟四种结果继续通过。

```sh
go test ./cmd/server -run '^Test(HistoryBatchHTTPGroupReachesLogin|LoginDeliveryValidationSeparatesOriginalFromCreate|HistoryLoginReauthorizationUsesOriginalBinding|HistorySelectedEgressManualCodeDelivery|HistoryEgressRequestRequiresBinding)$' -count=1 -timeout 45s
go test -race ./cmd/server -run '^Test(HistoryBatchHTTPGroupReachesLogin|LoginDeliveryValidationSeparatesOriginalFromCreate|HistorySelectedEgressManualCodeDelivery|HistoryEgressRequestRequiresBinding)$' -count=1 -timeout 60s
```
