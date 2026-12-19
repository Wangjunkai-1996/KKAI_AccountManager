# Plus 退役账务自动结算

2026 年 12 月 19 日北京时间 15:02:59，sys1 AUTH 切换至 `20261219T065930Z-plus-settlement`。沿用上一版生产源码树，只叠加 Plus 结算改动。保留了工作区其他未提交改动。该次发布时未提交或推送应用源码，也未发布 Sub2 或改动数据库结构。已上线的应用源码随后随 `74c94d7` 同步到 `origin/main`。

## 自动结算

结束时持久保存原 Sub2 账号和结算截止时间。每分钟扫描已结束且未结算的账本项，截止后等待两分钟再读用量，让异步日志先落地。完整日期读现有标准用量汇总，边界日期按请求时间过滤，使用左闭右开的区间。清退和结算独立，Sub2 软删除后仍可读取历史。临时失败会自动重试，更新时重新检查账本身份和归属。超出保留窗口、归属冲突或有证据表明日志不完整时，仍保留待核对。未增加人工处理入口。

## 线上结果

| 项目 | 读回结果 |
| --- | --- |
| AUTH #4000，原 Sub2 #18173 | 截止北京时间 13:28:04 的 63 笔用量，自动结算为 $21.28321210，实际成本 ¥5.49 |
| 全部批次，仅已结束 | 22 条，实际成本 ¥94.46，标准用量 $922.32468320，待核对 0，最终倍率 0.1024 |
| 批次 4a0b0f | 50 条，46 条在用，待核对 0，验收时当前倍率 0.0624 |
| 服务与路由 | active，重启 0，health、ready、宿主 socket 和公网认证检查通过 |
| 巡检与错误窗口 | 完整代次 26788 独立核对 672 个账号，错误账号 0，发布窗口 10 项错误计数均为 0 |

首次延迟验收因盘点按每分钟 100 条分页，未等到新实例读完 672 条而超时。切换前备份里也记录了正常分页进行中。保持新版本，在完整代次出现后沿用相同门槛补做延迟验收和独立盘点，无需重启、回滚或跳过检查。即时与延迟回执随该版本留存。 [验收摘要](acceptance-summary.json)

回退版本 `20261219T061732Z-image-plan-retry` 通过运行环境和副本兼容验证。备份 `/var/lib/openai-login/backups/accounts-before-20261219T065930Z-plus-settlement.db` 权限为 0600，完整性检查通过。备份中的 #4000 仍为修复前的 $21.27709570 待核对，验证了新账目由后台写入。精确源码树固定在本地 `refs/kkai/auth-releases/20261219T065930Z-plus-settlement`。

## 验证命令

- `go test ./cmd/server -run 'TestPlus|TestOfficialSub2CleanupFence' -count=1` 通过。
- `go test -race ./cmd/server ./internal/store -run 'TestPlus|TestOfficialSub2CleanupFence' -count=1` 在发布源码快照通过。
- `node --test cmd/server/plus-cost.test.cjs` 通过 13 项。
- `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -o "$bundle/openai-login-web" ./cmd/server` 成功。
- `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -trimpath ./internal/login -o "$bundle/kkai-auth-login-smoke"` 成功。
- 在 sys1 使用 `sudo -n python3 -B run-release.py stage` 验证隔离候选、浏览器及回退。使用 `sudo -n python3 -B run-release.py deploy` 完成切换和即时验收，再用同一套校验函数续做延迟验收。真实 Plus 成本接口及账本回读通过。

未运行全量套件，也没有为了验收额外创建、登录或清退生产账号。
