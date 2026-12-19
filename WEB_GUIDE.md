# KKAI_AUTH 网页版使用指南

更新时间：2026-10-03（Asia/Shanghai）

当前网页端有两种使用方式：本地 Mac 运行，或通过 SSH 隧道使用 sys1 上已经部署的服务。线上部署和故障状态以 `SYS1_DEPLOYMENT.md` 为准。

## 本地 Mac

```bash
cd /Users/tokk/Desktop/KKAI_AUTH
./start-local.sh
```

启动后访问 `http://127.0.0.1:8080`。脚本会构建 `cmd/server` 并准备 Playwright driver；默认使用实际 Chrome 的原生浏览器标识。需要实验兼容配置时再显式传入 `-browser-compat=true`。

## sys1 线上服务

```bash
cd /Users/tokk/Desktop/KKAI_AUTH
./open-sys1.sh
```

保持该终端开启，然后访问 `http://127.0.0.1:18082`。这是 SSH 本地转发地址，浏览器自动化实际在 sys1 上执行。

## 输入账号

账号框每行一个账号，支持：

```text
email---password---totp_secret
email----password----totp_secret
email----password----totp_secret----mail_code_api_url
```

第 4 段可填写邮箱验证码接口，例如 `https\://api.icmail.pro/api/free/v4/getcode?id=邮箱`。当 OpenAI 登录明确进入邮箱验证码页面时，系统会轮询接口返回 JSON 的 `code` 字段，取得验证码后自动填写并提交；`code: null` 或等待状态会继续轮询。链接会加密保存，`https\://` 写法也可直接粘贴。

开始处理前按规范化邮箱去重，重复账号只执行一次。默认逐个处理，可在页面选择 1–10 个并发；实际上限以服务端 `/health` 返回值为准。

## 代理

页面只填写一个 HTTP 代理地址，例如：

```text
http://user:password@proxy.example.com:8080
```

留空时使用启动命令中的代理；sys1 页面留空则尝试直接使用 sys1 IPv4 出口。代理地址必须能从实际运行浏览器的机器访问，sys1 页面中的 `127.0.0.1` 指 sys1 本机。

## 历史账号

账号状态、每次尝试、阶段、耗时和错误摘要写入 SQLite。密码、TOTP、代理凭据和 OAuth token 使用 AES-GCM 加密；历史接口和页面不返回敏感字段。

- “重新登录”只提交历史账号 ID，由服务端取出加密凭据。
- 历史列表支持邮箱搜索、状态筛选、排序、分页和账号详情时间线；详情只显示脱敏的尝试记录、错误码、HTTP 状态和耗时。
- 批量复活只允许失败、中断、停用或待确认删除状态，按顺序执行并显示结果；成功账号需要单独重新登录。
- 输入账号后会先做格式、邮箱、密码长度和重复检查；存在错误或重复时不会开始处理。
- 明确判定为官方删除的账号会从数据库清理。
- 停用、删除/停用不确定、普通 403 和 challenge 会保留，以便重试。
- 失败账号可以单独重试，也可以点击“重试全部失败”。

## 超时和错误

- 单账号默认总超时 3 分钟，包含浏览器操作、重试等待和代理回退。
- 默认首次尝试加 2 次重试，最多 3 次浏览器尝试；代理回退共享这份预算。CLI 的 `-retry 0` 关闭自动重试。
- `429`、`5xx`、challenge 和明确的临时网络/浏览器超时在预算内重试；普通 `4xx`、OAuth 拒绝、身份解析错误、地区限制和配置错误结束本轮。后台恢复遇到普通登录 `4xx` 会提示人工处理。
- challenge 在当前浏览器等待最多 25 秒，未通过再创建新浏览器。等待时间从 `Retry-After` 中扣除；本地退避约 2 秒、4 秒（±25% 抖动），上限 30 秒。合法 `Retry-After` 优先，不能在剩余总时限内等待则返回超时。
- 后台恢复是持久任务：challenge 失败后 15 分钟重试，连续失败指数退避、最长 1 小时；上游更长的 `Retry-After` 优先。任务不会仅因失败次数达到 3 次而永久停止。
- Cloudflare `403 cf-mitigated: challenge` 可能发生在邮箱输入前，页面未输入密码就结束并不表示密码错误。

## 当前线上限制

最近一次 sys1 复核中，服务健康检查正常，但 `auth.openai.com/oauth/authorize` 可能返回 Cloudflare challenge。因此“服务可访问”和“真实账号登录成功”是两个不同验收项；每次发布的真实 OAuth 验收范围以部署记录为准。

## 相关文档

- 新对话入口：`DOCS_INDEX.md`
- 项目交接：`NEW_CHAT_CONTEXT.md`
- sys1 部署：`SYS1_DEPLOYMENT.md`
- 当前速览：`STATUS.md`
