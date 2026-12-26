# KKAI AUTH

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

现有 Go 服务、SQLite 存储和内嵌 HTML/CSS/JavaScript。延续已有实现，未要求更换框架。

## Users

维护者通过中文管理界面处理大量 AUTH 账号及其原 Sub2 绑定，常需连续处理上百个异常账号。

## Product Purpose

保存 AUTH 登录结果并恢复对应原 Sub2 账号的可用性。AUTH 登录成功与原 Sub2 账号恢复可调度是不同的结果，必须分别展示。

## Operating Context

“批量处理”独立页面通过服务端 SQLite 队列执行原账号恢复，保存批次、逐项阶段及登录/交付回执，关闭页面后继续。普通 AUTH 批量登录仍使用原浏览器流程。

## Capabilities and Constraints

- 批量重试复用既有 AUTH 重登和原 Sub2 更新逻辑，保留原远端账号身份。
- 支持显式选择本批登录与长期绑定 IP，并选择 Sub2 分组。IP 一致性须有实际核验，不能以所选值冒充实测值。
- 本批恢复遇到邮箱验证码才跳过；历史验证码状态不阻止本次重试。普通单账号登录保留手填验证码。
- 成功标准为原 Sub2 账号经核验恢复可用。无绑定、执行失败、邮箱验证跳过、结果待核对须独立表达。
- 当前换 IP 在登录前写入并回读，登录失败也保留新绑定；分组在授权与凭据探测成功后更新。新页面须明确说明这些既有语义。
- 不在列表、日志或导出结果中暴露密码、邮箱验证码、代理口令或访问/刷新令牌。

## Product Principles

- 账号逐项可追踪，批次有可回看的记录。
- 原账号身份与出口一致性优先于表面完成率。
- 状态和操作位置稳定，详细技术日志按需展开。
- 任务不依赖浏览器页面存活，重复提交和中断后不得盲目重放登录或交付。

## Evidence on Hand

当前页面：cmd/server/index.html；批次界面：cmd/server/relogin-batches.js；执行服务：cmd/server/relogin_batches.go；持久化：internal/store/relogin_batches.go。用户在本会话提供了长错误结果截图，确认采用后台执行、持久化批次进度。
