# SQLite 绑定反查索引

**负责人**　存储开发。**交付物**　在现有建表迁移中增加一条普通索引，让巡检按目的地和远端账号 ID 反查时直接定位候选绑定。应用仍须读取所有匹配行并核对身份。代码已实施，新旧库、结果集合及实际查询计划验证见[实施记录](../auto-inspection-hardening-implementation-20261130.md)。

## 改动位置和语义

服务启动时，`store.Open` 打开 SQLite、设置单连接，再执行 `s.migrate()`。当前表以 `(destination_key, account_id)` 保证同目的地的本地账号唯一，另有 `(state, updated_at)` 索引。巡检的查询形如 `WHERE i.destination_key=? AND i.sub2_account_id=?`。正常绑定在详情 GET 前后各反查一次，异常分类和清退前也需要区分零个、一个或多个绑定。两个 ID 分别属于 AUTH 和 Sub2。[启动和迁移](../../internal/store/store.go#L197) · [表和既有索引](../../internal/store/store.go#L412) · [真实 SELECT](../../internal/store/store.go#L882) · [反查](../../internal/store/store.go#L950) · [详情后复核](../../cmd/server/sub2_import.go#L1041)

在 `migrate()` 创建 `sub2_imports_state_updated` 之后，同一段初始化 SQL 加入以下 DDL。建索引失败沿用现有启动迁移的错误返回。SQLite 为存量行构建索引，重复启动使用同一个名字。既有行的账号、操作号、状态和凭据版本均无数据改写需求。

```sql
CREATE INDEX IF NOT EXISTS sub2_imports_destination_remote
ON sub2_imports(destination_key, sub2_account_id);
```

索引须允许空远端 ID、重复远端 ID，以及不同目的地使用相同远端 ID。返回多行时由现有调用方报告冲突，不能加 `LIMIT 1` 选择任一绑定。原有 GET 前后的两次读取分别防止读前和网络返回期间发生换绑。旧版应用可以读取带额外普通索引的库。首次建索引的工作量随 `sub2_imports` 行数增长，实施时用测试库记录首次建索引和再次打开的结果。[绑定查询](../../cmd/server/sub2_missing.go#L55) · [异常分类](../../cmd/server/sub2_inspection_observer.go#L186) · [清退授权](../../cmd/server/sub2_import.go#L1734)

## 可复核的收益

审查时使用 Python SQLite 3.53.3 的内存数据库，从仓库提取表定义、迁移及 `sub2ImportSelect` 原查询，插入同一目的地下 1,000 个绑定并查找其中第 900 个。原计划仅按 `destination_key` 搜索，单次命中执行 5,043 条 SQLite VM 指令。添加普通双列索引后，计划同时按两列搜索，同一查询为 49 条。生产 SQLite 驱动、数据分布和上游响应耗时都可能不同。实施验收核对访问路径和结果集合，指令数用于复核收益量级。[当前驱动](../../go.mod) · [查询条件](../../internal/store/store.go#L951)

## 定向验收

1. **新库和旧库。** 用 `testStore` 初始化新库。另建临时库，删除测试库中的新索引以模拟前版，写入含重复映射和待交付空远端 ID 的记录，关闭后用 `Open` 重开两次。读取 `pragma_index_list('sub2_imports')` 与 `pragma_index_info('sub2_imports_destination_remote')`，核对索引存在且非唯一，列顺序正确，前后行数、ID、绑定状态一致。旧凭据版本字段迁移沿用现有用例。[旧库重开样例](../../internal/store/sub2_links_test.go#L91)
2. **结果集合。** 为目的地 A 插入两个不同 AUTH 账号、同一远端 ID 的绑定，为 B 插入同号绑定。用 `ListSub2ImportsForRemoteID` 验证 A 返回两个、B 返回一个、未出现的 ID 返回零个。对 A 的异常执行详情分类，期望 `binding_conflict`，远端写请求为零。断言集合时按主键比对，SQL 没有指定返回顺序。
3. **查询计划。** 在有代表性的合成样本下，对 `sub2ImportSelect` 加现有两个条件执行 `EXPLAIN QUERY PLAN`，保存 `i` 使用双列等值查找的计划和查询结果。使用相同数据及投影测量前后差异。自动测试检查索引定义和语义，避免绑定 SQLite 某个版本的完整计划字符串或固定耗时。

拟把迁移、目的地隔离和重复映射断言放入 `TestSub2ImportRemoteLookupIndex`，并扩展既有观察器表驱动用例。首条命令需在新增测试落地后执行。

```sh
GOPROXY=off go test ./internal/store -run '^Test(Sub2ImportRemoteLookupIndex|Sub2ImportCredentialVersionMigration)$' -count=1 -timeout=60s
GOPROXY=off go test ./cmd/server -run '^TestInspectionObserver(FullRemoteInventory|RetainsUnverifiedErrors)$' -count=1 -timeout=60s
```
