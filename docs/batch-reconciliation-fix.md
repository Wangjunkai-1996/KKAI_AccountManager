# 批次提交与自动核对修复

已发布生产版本 `20261227T102635Z-batch-reconcile`，功能提交 `def9d64` 已推送。四条旧 review 已由后台自动结案并释放占用，完整发布验收通过。保留工作区原有未提交改动，本轮未主动触发真实登录。[发布与验证记录](evidence/20261227T102635Z-batch-reconcile/release-result.md)。

## 修复结果

原实现通过唯一索引防止同一账号同时执行，但将任何一个冲突都作为整批事务失败。新实现保留执行互斥，为有旧任务的账号创建等待项，其他账号正常入队。原任务结束后自动推进等待项，不需要人工核对。

后台按持久化期限检查旧 review 项，读取登录尝试、原目标交付回执和必要的远端账号状态。失败登录完成出口回读后结案。成功登录与交付入队使用已有原子事务，没有生成交付任务的终态登录记为未恢复。已完成交付仍检查身份、出口、分组和可用性，避免把授权成功直接计为恢复。

服务中断后的已终止尝试同样自动核对。远端读取失败一分钟后可再检查，其他账号继续处理。目标或回执不一致会保留对应项，不能以超时推断写入失败。

每个账号最多一条等待项。重复请求返回原批次，换请求编号也不会重复追加等待任务。原任务已恢复成功时，等待项说明原任务已成功并停止重复登录。暂停、继续、取消和重启均覆盖等待状态。执行前继续校验绑定及登录资料版本。

页面显示后台核对、等待原任务、核对时间以及原批次入口。提交错误显示在按钮上方，刷新不会覆盖。发布检查计入运行批次的等待项，候选隔离会清除等待状态。

## 本地验证

以下检查全部通过。使用模拟服务和合成数据，未运行全仓测试。

```sh
go test -race ./cmd/server ./internal/store -run '^TestReloginBatch' -count=1 -timeout=90s
node cmd/server/client.test.cjs
node --check cmd/server/relogin-batches.js
python3 scripts/auth-stage-release_test.py
python3 scripts/auth-deploy-release_test.py
PLAYWRIGHT_MODULE_PATH=/Users/tokk/.npm/_npx/90f472951aa004bd/node_modules/playwright PLAYWRIGHT_EXECUTABLE_PATH=/Users/tokk/Library/Caches/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-mac-arm64/chrome-headless-shell node cmd/server/history-batch.e2e.cjs
git diff --check
```

最终 Go race 定向检查分别用时 20.374 秒和 9.299 秒。验证覆盖了以下实际行为。

- 111 个账号含 4 个旧 review 项，批次仍完整创建，107 个排队、4 个等待。旧项结案后 111 个均可排队。
- 8 个并发新请求竞争同一账号，只创建一条等待项，各请求中的其他账号仍正常入队。
- 出口变更结果未知、服务中断和授权成功未交付的旧项自动结案，等待的新意图自动继续。
- 回执补齐后核验成功，无重复登录或重复交付。跨目标、原账号或 operation 不匹配不会误判成功。
- 远端故障保持自动核对并保存重查期限，恢复后可以结案。
- 暂停、取消、重启恢复、请求幂等以及原任务成功后不重复执行。
- 页面自动刷新、错误持久展示、焦点和筛选保留，以及桌面和移动端布局。

## 边界

修复解决旧批次冲突导致整批无法提交的问题。真实登录仍可能遇到账号失效、邮箱验证码、出口不可用或上游拒绝，这些都会作为对应账号的结果展示。无法确认的远端结果会继续等待，不会阻止其他账号提交。

新增 waiting 状态与唯一索引。旧版本无法执行等待项，回退前应处理或取消这些待执行意图。本轮候选、即时、延迟及独立盘点验收已通过。
