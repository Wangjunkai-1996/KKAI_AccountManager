# Plus 五小时自动激活 · 本地实现和审查记录

2026-12-20　KKAI_AUTH 基线 `9847b0a` 工作树。[本轮默认策略与验收](../evidence/20261220T124258Z-plus-default/release-result.md) · [开发总览](README.md) · [运维检查](operations.md) · [验收矩阵](testing.md)

## 如何使用

1. 在账号表打开「Plus 自动激活」查看是否运行以及覆盖数。首次配置的巡检默认开启。现有和新增的有效、唯一绑定 Plus 主账号会在巡检时自动加入。旧库已经保存的关闭状态仍生效，需由管理员明确开启。
2. 在汇总面板确认模型和覆盖数，开启自动激活。已有自然流量的账号会直接等待实际重置点。疑似空闲的账号需两次独立样本，之后可能消耗一次真实模型额度。无需开启自动恢复。
3. 默认允许暂停调度时激活。勾选账号，点「管理自动激活」可选「排除自动激活」或「暂停时不激活」。分别用「恢复默认参与」或「允许暂停期间激活」撤销对应例外。单次最多 100 个。这些选择按目的地和 AUTH 账号保存，换绑、重启和恢复调度不会清除。
4. 在账号详情看下一次检查时间、出口状态和最近结果。待核对可申请只读复查。「停止自动激活」立即禁止登记新请求，已登记的请求仍可能生效。关闭不清除范围或历史记录，移出账号才会删除其参与资格。

**启用前先核实普通额度查询的副作用。** 当前默认只接受可见的 `extra.auto_reset_credit_enabled=false`。字段缺失时显示兑换或付费风险，连额度查询也不发。仅当运维已查明部署版本的缺省语义为关闭、服务身份能完整看到此字段且普通查询不会触发兑换，才可在该 AUTH 服务进程设置 `AUTH_PLUS_ACTIVATION_MISSING_RESET_DISABLED=true`。该选项只适用于缺字段，显式开启、非布尔值或缺少整个 extra 仍拦截。本次发布前已核验并启用此配置。Sub2 变更后应重新确认其缺省语义和可见性。

## 实际实现

| 部分 | 落点与行为 |
|---|---|
| 调度 | [巡检入口](../../cmd/server/sub2_monitor.go) 在分页盘点前同步本地范围并唤醒 [3 个执行者](../../cmd/server/plus_activation.go)。启用、加入、授权和人工核对也会通知。只领取本地到期目标，到期后用新鲜详情和实时额度复核。使用本地已确认的截止点，不将原盘点缓存作为触发依据。巡检每轮完成后再等一分钟，耗时和排队产生自然延迟。没有固定两三分钟等待，也没有延迟上限承诺。|
| 上游 | [判定逻辑](../../cmd/server/plus_activation_quota.go) 校验 18000 和 604800 秒窗口、采样时间和周用量。周已用达到 95% 暂缓。两次独立观测间隔至少 20 秒，误差 3 秒，通常下一轮采第二份。发送前 0% 且重置点随采样后移才派发。发送后需成功终态、固定截止点和吻合的窗口起始时间才能确认。 |
| 防重 | [SQLite](../../internal/store/plus_activation.go) 使用设置、范围、例外、周期及事件五张表和索引。以工作区摘要及上轮确认的截止点去重，首次用 0。租约 5 分钟，单次任务上限 4 分钟，探测最多 90 秒。先提交意图再发一次 `gpt-6-luna`。失联后只读核验，正常按意图后约 1、3、10 分钟复查，受限制和巡检节奏影响。用尽次数转人工。空闲证据不能清除未决意图。 |
| 权限 | [管理接口](../../cmd/server/plus_activation_api.go) 使用原管理员会话、同源校验、目的地、修订号和绑定版本。[存储投影](../../internal/store/plus_activation_management.go) 只返回允许字段，按北京时间统计。查看页面不探测。显示的已派发数按持久化意图计算，网络中断可能导致上游实际收到数更少。 |
| 出口 | [出口校验](../../cmd/server/plus_activation_egress.go) 检查已加载代理、池成员、主线路、当前业务并发和可用身份观测，发送前重读配置。仅允许已验证配置类别，无代理的旧式配置暂缓，明确的池内直连可以使用。冲突不发，不更换代理。显示 configured 仅表示沿用配置，未证明该次公网 IP 相同。 |
| 发布 | [候选脚本](../../scripts/auth-stage-release.py) 关闭隔离副本开关。[切换脚本](../../scripts/auth-deploy-release.py) 遇到开关未关、租约在途、部分表缺失或计数不可用时阻止切换。保留未决意图。正式操作仍需检查实例唯一性、页面在途数、数据库备份和回滚兼容。 |

## 上游 401 入队与历史复查修复

[修复、定向验证和部署记录](../evidence/20261220T133359Z-plus-recovery/release-result.md)列出了上线前基线。派发前的上游 401 满足条件才提交到现有队列，激活工作者不直接改变调度。再次读取详情期间不持配置锁。提交前在同一事务内复核绑定、凭据、租约、最新任务和当前占用。进行中的 checking 仍然互斥，过时的 pending 不再阻塞。两类开关保持独立，关闭自动恢复仍可激活，关闭自动激活不撤销已提交的恢复任务。

## 单账号额度鉴权修复

[修复记录与验收结果](../evidence/20261220T130517Z-plus-quota/release-result.md)记录了线上单账号鉴权失败触发全局保护的原因、判定条件及回归用例。

## 默认参与版审查

同步在本地短事务中完成，只在范围实际改变时写入版本事件。幂等巡检不会重置在途租约或上次派发周期。排除和仅调度时参与的偏好独立于远端绑定存储。验证覆盖首次启动、已关闭的旧库、暂停账号、新增、套餐升级、换绑、显式排除和重启。见[本轮验证清单](../evidence/20261220T124258Z-plus-default/release-result.md)。

## 首版审查结论

后端、前端和测试并行起步。并行会话因本地额度保护中断，后续集成、检查和修复由主会话完成。以下是针对实际差异的自审记录，尚无独立复审签字。

| 优先级 | 发现和处理 | 本地证据 |
|---|---|---|
| 高 | 复用自动恢复判断会把受管绑定与恢复开关联动。拆开开关和任务占用判断，保留巡检权限及未决写入阻断。 | ClaimManagedBinding、ConcurrentMonitor，分页请求挂起且自动恢复关闭期间单次派发 |
| 高 | 同一工作区重复映射、旧租约、换绑和派发后重启有重复风险。增加重复映射排除、事务复核和跨绑定的周期唯一约束。 | ClaimDuplicateWorkspace、RestartIntent、ConcurrentDispatch、StopDuringRead |
| 高 | 代理缺失、主线路切换或兑换配置未知可能让请求走错出口或产生额外消耗。加强代理和池成员核对，显式区分缺失与开启。 | Egress、ChangedExit、Guards、ResetCapability |
| 中 | 缓存中尚未到期的账号会提前结束队列处理。改为继续领取并让忙账号延后。 | ClaimBacklog 模拟 536 个绑定，首个忙，后续 535 个依次领取，再处理首个 |
| 中 | 停机后较晚的自然开窗可能被归给上次探测。仅将时间吻合的成功请求标记为确认。 | LateWindow 仅一次派发，跨窗结果为来源未明 |
| 中 | 新按钮沿用旧样式时悬停对比度偏低。局部调整颜色并与基线比较。 | 三种宽度的交互测试和样式扫描 |

**覆盖范围**　A01、A04–A10、A13–A15 以模拟 HTTP、SSE、合成 DTO 和临时数据库验证主要路径。空闲同周期 1 次，下一周期累计 2 次，自然流量 0 次，结果不明重启和人工复核后仍为 1 次。A02 用挂起的分页请求验证解耦。A03、A11 以本地 536 项队列和竞争测试覆盖，未模拟全池真实网络负载。A12 验证停止、只读、迁移失败回滚、重开及候选副本，未运行真实旧二进制切换。未测全池延迟分位数、正式凭据权限、实际 IP 或真实模型消耗。外部业务流量可能在最后一次 GET 与 POST 之间抢先开启窗口。

## 首版离线验证命令与结果

从项目根目录执行。仅跑关联范围，跳过全仓测试、构建和上线操作。下列 Go 数量按匹配的顶层测试统计，竞态项与普通项重叠。

```sh
go test ./internal/store -run '^TestPlusActivation' -count=1 -timeout=90s
go test ./cmd/server -run '^Test(PlusActivation|RecoveryVerifySSE|RecoveryVerifyProbeHTTP|Sub2Monitor|Sub2TempUnschedulableMonitor)' -count=1 -timeout=120s
go test -race ./internal/store ./cmd/server -run '^TestPlusActivation(Claim|Restart|Stop|Concurrent)' -count=1 -timeout=120s
node --check cmd/server/client.js
node cmd/server/client.test.cjs
ACTIVATION_SCREENSHOTS=docs/plus-window-activation-development-20261220/evidence node cmd/server/plus-activation.test.cjs
python3 scripts/auth-stage-release_test.py
python3 scripts/auth-deploy-release_test.py
```

以上均通过。存储 5 项，服务端 39 项，竞态 10 项。浏览器使用本机已安装的 Playwright 与 Chromium，全部页面和接口由测试拦截。换机器时将 NODE_PATH 指向已有的 Playwright 模块目录。覆盖 Esc、跨页选择、部分成功、409、旧 GET 晚到、停止响应丢失后读回及 401。样式工具在基线和当前文件均返回 2，按规则、级别和摘要比对，两份报告均有相同的 23 条既有提示。

```sh
git show HEAD:cmd/server/index.html > /tmp/kkai-activation-base.html
~/.codex/skills/impeccable/scripts/impeccable detect --json /tmp/kkai-activation-base.html > /tmp/kkai-activation-base.json
~/.codex/skills/impeccable/scripts/impeccable detect --json --changed > /tmp/kkai-activation-impeccable.json
gofmt -l cmd/server/plus_activation*.go cmd/server/{main,sub2_monitor,sub2_recovery,sub2_recovery_verify}.go internal/store/{store,plus_activation*}.go
git diff --check -- DOCS_INDEX.md cmd/server/{client.js,index.html,main.go,sub2_monitor.go,sub2_recovery.go,sub2_recovery_verify.go} internal/store/store.go scripts/auth-{stage,deploy}-release{,_test}.py
```

## 合成界面截图

| 宽度 | 全局关闭 | 暂停授权 | 出口冲突 | 部分成功 | 待确认 |
|---|---|---|---|---|---|
| 1440 px | [开关](evidence/1440-off.png) | [授权框](evidence/1440-paused.png) | [账号行](evidence/1440-conflict.png) | [跳过明细](evidence/1440-partial.png) | [统计](evidence/1440-pending.png) |
| 1100 px | [开关](evidence/1100-off.png) | [授权框](evidence/1100-paused.png) | [账号行](evidence/1100-conflict.png) | [跳过明细](evidence/1100-partial.png) | [统计](evidence/1100-pending.png) |
| 390 px | [开关](evidence/390-off.png) | [授权框](evidence/390-paused.png) | [账号行](evidence/390-conflict.png) | [跳过明细](evidence/390-partial.png) | [统计](evidence/390-pending.png) |
