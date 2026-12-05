# 401 复活后临时不可调度：#17739 排查记录

日期：2026-12-05；下列时间均为北京时间。范围为只读诊断，未改应用代码、部署、重登或修改生产账号。

## 结论

Sub2 #17739 对应 AUTH #2636，恢复任务 #2389。首次真实 `token_revoked` 已被正常发现、重登和写回；约 27 分钟后，一个**新业务请求**收到外层 HTTP 401、内层说明为 503 并发过载的响应。Sub2 未识别该包装形式，按凭据 401 再次进入临时不可调度。AUTH 后续探测成功，但复检不检查临时不可调度字段，因此仍标记通过。

这次不是原复活收尾漏开调度，也不是复活前旧请求迟到。手工恢复状态的日志与用户反馈一致。

## 账号时间线

| 时间 | 证据 |
| --- | --- |
| 16:35:30.754 | 业务请求返回 401；错误记录 #3837709 为 `token_revoked`，消息 `Encountered invalidated oauth token for user, failing request`。 |
| 16:35:38.208 | AUTH 的 Sub2 `/probe` 报 401；16:35:38.219 创建恢复任务 #2389。 |
| 16:35:52.024 | `POST /api/v1/admin/accounts/17739/apply-oauth-credentials` 成功。新凭据版本 #3447，原版本 #3446。 |
| 16:35:53.513 | 写回后的 `/probe` 成功。 |
| 16:35:53.561 | `/schedulable` 成功；16:35:53.577 AUTH 保存 completed，文案“凭据已更新，Sub2 检测通过并已开启调度”。 |
| 16:36:25.494 | 第一轮延迟 `/probe` 成功。 |
| 17:03:15.946 | 新业务请求 `e63e6e7e-3ddc-4910-9eed-13b52df413c5` 开始，17:03:15.969 派发到 #17739。 |
| 17:03:16.690 | 该请求收到外层 401，切换到另一个账号。错误记录 #3837759 保存下述并发过载正文；最终请求通过其他账号完成，并不代表 #17739 已恢复。 |
| 17:05:56.633 | 第二轮延迟 `/probe` 成功；17:05:56.646 AUTH 将 round=2 标为 passed。 |
| 17:10:52.781 | `POST /api/v1/admin/accounts/17739/recover-state` 返回 200，与用户手工恢复时间对应。 |
| 17:16:40 采样 | #17739 为 active、schedulable=true，temp/rate-limit/overload 字段为空，恢复 marker 为 task=2389、credential_attempt_id=3447。这是人工操作后的快照。 |

错误 #3837759 的关键字段：

```json
{
  "status_code": 401,
  "request_id": "e63e6e7e-3ddc-4910-9eed-13b52df413c5",
  "account_id": 17739,
  "error": {
    "code": null,
    "type": "authentication_error",
    "message": "authentication failed (status=503): {\"error\":\"Too many concurrent requests\"}"
  }
}
```

以上来自 Sub2 上游错误详情和容器日志；未读取或保存用户请求正文及凭据。相邻账号 #17737 的只读详情中也残留同类 `OAuth 401: authentication failed (status=503): ...` 原因，但其临时期限在采样时已过，且另有限流，不能将其当前不可调度全部归于同一原因。

## 代码断点

Sub2 生产镜像为 `kkai/sub2api:v0.2.27-da2c61c021`；核对精确本地提交 `da2c61c021d0ade5dfe769e31594a830df149ded`，目录 `/Users/tokk/Documents/Codex/2026-08-09/li/work/sub2api-v0.2.27-kkai`。

- `backend/internal/service/openai_gateway_upstream_errors.go:185` 的容量错误识别只包含 overloaded 和固定 service busy 文案；`openai_gateway_passthrough.go:1692` 另识别 `server_is_overloaded/slow_down`。本次包装形式未命中。
- `backend/internal/service/openai_account_runtime_block_fastpath.go:103` 的请求级容量分支未命中，185 行进入通用错误处理。
- `backend/internal/service/ratelimit_service.go:452` 按外层 401 处理，529–535 行设置 OAuth 临时冷却，保留 active。代码默认冷却为 10 分钟；本次未完整读取运行配置，不把默认值当作精确线上截止时间。
- AUTH [sub2_recheck.go](../cmd/server/sub2_recheck.go#L118) 在成功探测后调用 [verifySub2RecoveryRuntime](../cmd/server/sub2_recovery_verify.go#L498)，只核 active 与空 error_message，不核 `temp_unschedulable_until/reason`，随后保存 passed。
- AUTH 的 `/probe` 有意不清状态，以免一次成功覆盖并发失败。人工 `/recover-state` 则会清恢复范围内的运行时限制。因此两种操作结果不同。
- AUTH 巡检的远端错误观察入口要求 status=error（`sub2_inspection_observer.go:277`），active 的临时冷却不会从该入口进入同样的恢复处理。不能据此扩展为“所有 active 账号都不检测”。

原复活写回确实会清状态：Sub2 `account_handler.go:1881` 调 `ClearAccountError`，`admin_account.go:1579` 包含清除数据库临时不可调度。此次 AUTH 完成文案也没有“冷却期间不可调度”。泛化为“复活从不清临时状态”不符合证据。

## 修复建议

后续决策：用户确认本期只改 AUTH，探测成功后直接调用现有临时不可调度清理接口，并接受连带清除模型级限流。最终实施边界以 [开发规格](auth-temp-unschedulable-recovery-development-20261205.md) 为准；以下两点保留为排查时的初始建议，不再作为必须修改 Sub2 或按原因白名单清理的要求。

1. 首先修正 Sub2 对这一明确包装形式的分类，复用现有请求级容量故障、有限重试和 503 路径。匹配须限定外层 401、认证包装、内层 status=503 及明确并发过载消息，并排除真实 `token_revoked` 等凭据失效码；不能仅靠包含 `503` 或放行全部 401。
2. AUTH 延迟复检增加临时冷却状态判定，探测成功但仍受限时保留“等待冷却/继续核对”，不直接报告完整通过。若要主动解除限制，必须限定原因为已验证的可恢复错误，并防止覆盖新发生的失败。不要直接把只读 `/probe` 换为会清除所有运行状态的 `/test`，也不要盲调 `/recover-state` 清掉正常配额或人工暂停。

## 核查命令与边界

通过 SSH 别名 `sys1`（实际主机 `ovh-sys1-prod`、用户 `tokk`）执行受限 Python 只读查询。SQLite 使用 `file:/var/lib/openai-login/data/accounts.db?mode=ro`、读事务；API 管理凭据仅在远端进程内使用，输出采取字段白名单。

核查对象与实际命令：

```sh
ssh -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -'
# 上述 stdin 脚本执行只读 SQLite SELECT、管理 GET，以及以下日志读取：
docker logs --since 2026-12-05T08:25:00Z --until 2026-12-05T09:18:00Z kkai-sub2api-blue
docker logs --since 2026-12-05T09:00:00Z --until 2026-12-05T09:06:00Z kkai-sub2api-blue
```

管理 GET：`/api/v1/admin/accounts/17739`、`/api/v1/admin/ops/upstream-errors?account_id=17739&page_size=30&start_time=2026-12-05T08:25:00Z&end_time=2026-12-05T09:18:00Z`、`/api/v1/admin/ops/upstream-errors/3837759`、`/api/v1/admin/ops/upstream-errors/3837709`，均返回可解析结果。最初遗漏 `/api/v1` 的详情请求返回非 JSON，已纠正；该失败不作为状态证据。

AUTH 线上 SOURCE 记录提交 `72609c8d79e6633b48cb889a31a5f625b1347889`，本地 HEAD 为 `523d34d55dbf7eba1e612e72c93c35e74692da31`。以下核对确认上述四个链路文件与生产记录的源码提交一致：

```sh
git diff --quiet 72609c8d79e6633b48cb889a31a5f625b1347889 HEAD -- cmd/server/sub2_recovery.go cmd/server/sub2_recheck.go cmd/server/sub2_recovery_verify.go cmd/server/sub2_inspection_observer.go
git diff --check
```

本轮只新增诊断文档，未运行单元测试或完整套件；没有主动触发收费模型请求。生产账号在排查前已由用户恢复，未保存其异常当时的数据库快照；具体临时限制的写入由新 401 日志、错误正文、生产精确源码和人工恢复记录交叉支持，不能声称直接读到了当时的截止时间。尚未实施修复或做修复后的回归/生产验收。
