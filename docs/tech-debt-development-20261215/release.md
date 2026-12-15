# 发布检查与旧入口清理开发规格

2026 年 12 月 15 日 · 待实施

本文对应总方案第 3、6 项。第 3 项验证发布检查所读取的供应列表契约。第 6 项清理旧代码及其静态资源发布清单。两项都涉及同一组 Python 文件，按总方案的批次依次修改并保留工作区中已有的字段检查。 [两批优化实施方案](../tech-debt-optimization-plan-20261215.md)

## 第 3 项 · 发布检查验证供应列表首页

### 请求和响应契约

现有检查以管理员会话请求 `GET /api/image-supply/accounts?view=bindings&page_size=1`。Go 处理器默认 `page=1`，存储层在同一个只读事务中计算列表和汇总。当前 Python 用例把 `total=1`、`rows=[]` 当成成功响应。保持现有请求路径，在检查脚本内验证该响应。 [请求与现有检查](../../scripts/auth-free-release-check.py#L184) · [处理器](../../cmd/server/image_supply.go#L596) · [只读事务](../../internal/store/image_supply.go#L1157) · [现有模拟响应](../../scripts/auth-free-release-check_test.py#L80)

| 字段 | 必须通过的条件 |
| --- | --- |
| `overview` | 保留既有严格字段集、非负计数和各汇总等式 |
| `page`、`page_size` | 都是严格整数 `1`，Python 的 `True` 也应拒绝 |
| `total`、`rows` | 总数是非负严格整数，行数据是数组且长度为 `min(total, page_size)` |
| `as_of` | Go `time.Time` 序列化后的 UTC RFC 3339 时间戳，接受秒和可选小数秒 |
| `account_id`、`source_version` | 每行账号 ID 为正整数，来源版本为非负整数。缺少登录观测时允许版本 `0` |
| `email` | 字符串或 `null`。缺少本地来源时指针可为空 |
| `image_supply`、`image_actions` | `image_supply` 为对象或 `null`。对象复用现有嵌套字段校验。`image_actions` 为数组，空数组合法，全部元素沿用已有允许值 |

外层字段集固定为 `overview`、`rows`、`total`、`page`、`page_size`、`as_of`。每行仅允许表中五个行字段。`total` 的分页断言取自行列表自身，现有 `overview` 的不同聚合条件仍分别核验。 [页面与行 DTO](../../internal/store/image_supply.go#L817) · [页面 DTO](../../internal/store/image_supply.go#L864) · [来源版本和邮箱](../../internal/store/image_supply.go#L492) · [行生成](../../internal/store/image_supply.go#L906) · [分页实现](../../internal/store/image_supply.go#L1207)

### 最小代码改动

1. 在 `scripts/auth-free-release-check.py` 把 `check` 中当前供应响应检查收拢到一个本地 `validate_image_supply_page` 函数，返回已验证的 `overview`。先验外层结构、分页和时间，再逐行检查，最后保留原有汇总断言及汇总返回值。使用现有 `fields`、`require` 和 `validate_image`，用标准库校验时间戳。时间格式错误统一归入固定的检查错误。
2. 供应列表按 `ImageSupplyRow` 验证结构，然后与 Free 账号列表一样调用 `validate_image`。诊断和当前任务的嵌套字段沿用现有白名单。
3. 检查失败走现有 `CheckFailed` 和 CLI 非零退出，只输出固定错误原因。保留已有成功输出中的端口、资产哈希和聚合计数。账号行、邮箱、凭据、HTTP 响应正文和 Python 解析异常正文均不进入结果或错误日志。 [校验函数](../../scripts/auth-free-release-check.py#L41) · [CLI 输出与异常收敛](../../scripts/auth-free-release-check.py#L213)

### 回归用例

在 `FreeReleaseCheckTests` 中根据 Go DTO 手写一份使用合成数据的行样本。已有 `test_release_metadata_no_personal_output` 的供应列表改用这条正向样本。旧的矛盾响应走同一个 `check` 入口，断言确实被拒绝。其余边界用具名用例和 `subTest`。每个用例构造自己的响应，便于区分夹具和校验器的错误。 [现有 Python 测试](../../scripts/auth-free-release-check_test.py#L13)

| 建议用例 | 输入 | 应观察到的结果 |
| --- | --- | --- |
| `test_image_supply_page_accepts_valid_responses` | `total=0` 和空数组。`total>1` 和一条合法行。空邮箱、版本 `0`、空动作数组与可空供应字段。在时间戳中覆盖有无小数秒 | 均通过，返回已验证的汇总 |
| `test_image_supply_page_rejects_invalid_pagination` | `total=1` 和空数组。首页两行。`rows=null`、缺必填字段、页码不为 `1`、页长不为 `1`、布尔或负数总数、无效 `as_of` | 均以固定原因拒绝 |
| `test_image_supply_page_rejects_invalid_row_metadata` | 行不是对象、缺字段、布尔 ID 或版本、错误类型邮箱或动作。额外行字段或嵌套字段包含合成凭据标记 | 均拒绝，异常文字不包含合成标记 |
| `test_release_metadata_no_personal_output` | 走实际 `check`，令首页行含独立的合成邮箱和身份标记。复制同一响应，仅将其 `rows` 置空并保持 `total=1` | 正向结果没有账号行或标记。负向响应被实际检查拒绝，错误没有响应正文 |

### 定向验证与完成条件

以下命令在改完检查脚本后运行，`fetch` 使用测试内的模拟响应。

```sh
python3 -B scripts/auth-free-release-check_test.py
```

完成记录附 Python 测试名与结果，给出原矛盾响应由通过变成失败的验证结果。验收使用模拟 HTTP 响应。

## 第 6 项 · 清理旧 Go 入口、HTML 和 JS

### 当前证据与删除顺序

| 资源 | 已知引用 | 实施动作 |
| --- | --- | --- |
| `cmd/server/main_fixed.go` | 文件带 `go:build ignore`。已知文件名引用来自历史材料 | 确认没有脚本以文件名直接运行后，与旧 HTML 一起移除 |
| `cmd/server/batch.html` | 当前 `index.html` 和服务路由未加载该页面。历史源码清单包含它 | 确认无人工或工具入口后移除 |
| `cmd/server/free-accounts.js` | 当前 `index.html` 没有该脚本。Go 仍嵌入并注册静态路由，Python 发布清单与专用测试仍引用它 | 确认没有现行外部调用后，在同一改动中移除旧文件、嵌入变量、静态路由、专用测试，以及 `ASSETS` 中的对应条目 |

源码位置见 [旧 Go 入口](../../cmd/server/main_fixed.go#L1) · [旧 HTML](../../cmd/server/batch.html) · [当前页面脚本](../../cmd/server/index.html#L2749) · [Go 嵌入](../../cmd/server/main.go#L31) · [静态路由和 JSON 路由](../../cmd/server/main.go#L245) · [哈希清单](../../scripts/auth-free-release-check.py#L14) · [旧脚本专用测试](../../cmd/server/free-accounts.test.cjs#L70)。

开始删除前用下列本地命令查明现行脚本与文档引用，将结果记入实施记录。通用文件名 `batch.html` 和相近路由需要逐条区分。逐个判断现有启动脚本、发布脚本和已知调用方是否消费目标文件或静态 URL。有现行依赖的资源在调用方迁移前保留。仓库证据能说明当前页面是否引用该资源，外部使用情况需由已知调用方的信息补充。

```sh
rg -n 'main_fixed\.go|batch\.html|free-accounts\.js|freeAccountsJS' cmd scripts Dockerfile docker-compose.yml Makefile
rg -n 'main_fixed\.go|batch\.html|free-accounts\.js|freeAccountsJS' --glob '*.sh' --glob '*.md' --glob '!docs/evidence/**' --glob '!docs/**/evidence/**' .
```

### 联动改动

1. 第一步删除确认无依赖的旧 Go 和 HTML 文件，检查当前编译入口、页面入口及交付文档仍一致。旧版本 `SOURCE.json` 中的文件哈希继续保留。 [当前 Go 入口](../../cmd/server/main.go#L148)
2. 第二步同批删除旧 JS 文件、`freeAccountsJS` 的 `go:embed` 声明、`/api/free-accounts.js` 的 `HandleFunc`、`free-accounts.test.cjs` 和 Python `ASSETS` 中同名路由。继续提供 `/api/free-accounts` JSON 和当前供应页模块。路径回落到 `serveIndex` 后，已认证访问旧 JS 得到 `404`。未认证请求仍由现有管理员中间件返回 `401` 与 `admin_auth_required`。 [静态路径兜底](../../cmd/server/main.go#L682) · [中间件](../../cmd/server/admin_auth.go#L138)
3. 扩展已有 `test_static_manifest_matches_registered_scripts`，从真实 `index.html` 提取本地 `<script src>`，与已注册的 `.js` 路由、`ASSETS` 中 JS 键做集合核对。现有唯一的 HTML 清单键 `/` 对应 `index.html`。继续断言每个条目有对应文件和 `go:embed`。当前活动资产由五个脚本和入口 HTML 组成。若有经确认的外部脚本路由需要保留，其用途应在测试中明确，避免误判为废弃。 [现有资源测试](../../scripts/auth-free-release-check_test.py#L143) · [入口 HTML](../../cmd/server/index.html#L2749)
4. 已生成的候选及旧版产物继续配套其版本的 `SOURCE.json`、检查脚本和资产清单。用修改后的脚本重新生成当前构建对应的哈希。重验旧版本时使用同版脚本及清单，避免拿新版资产集合验证旧二进制。 [清单生成命令实现](../../scripts/auth-free-release-check.py#L213) · [历史源码清单](../evidence/20261130T143549Z-image-batch-login/SOURCE.json)

### 回归矩阵

| 检查点 | 本地证据 |
| --- | --- |
| 当前首页和五个脚本 | `index.html` 引用、Go 注册、嵌入文件与清单一一对应。实际入口按当前版本提供脚本时，脚本响应字节匹配同次构建清单的 SHA-256 |
| 管理员认证边界 | 活动脚本未认证时为 `401`。已认证读取旧静态路由为 `404`。带会话读取现有 `/api/free-accounts` 仍为 `200` 且 JSON 契约一致 |
| 当前页面行为 | 既有供应页交互用例仍覆盖列表和空态。旧 JS 专用用例随废弃实现删除 |
| 旧路由运行时证据 | 可在本地临时实例执行上述 GET，使用全新数据目录和本地测试管理员。若用 `httptest` 增加回归，调用应用实际路由或复用实际注册函数，避免测试手工模拟已删除的路由 |
| 旧发布复核 | 历史清单及源码证据仍保有原有哈希。当前清单不再列旧静态 URL |

### 定向验证与完成条件

以下命令验证当前页面、稳定的 JSON 契约、管理员边界与资产清单。若第 6 项加入了使用实际注册的 `TestRetiredFreeAccountsScriptRoute`，追加到 Go 命令的 `-run` 表达式。

```sh
node --test cmd/server/free-image-supply.test.cjs
go test ./cmd/server -run '^(TestFreeAccountAPIReadOnly|TestAdminLoginAndSessionBoundary)$' -count=1 -timeout=30s
python3 -B scripts/auth-free-release-check_test.py FreeReleaseCheckTests.test_static_manifest_matches_registered_scripts
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
```

记录本地引用核对、实际路由响应和资产哈希匹配结果。任何仍有活动依赖的资源具体列出调用方，并标记该资源的清理待迁移。
