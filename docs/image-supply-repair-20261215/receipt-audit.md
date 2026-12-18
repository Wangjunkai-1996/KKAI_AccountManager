# 写入回执离线对账

`scripts/receipt_audit.py` 只读取标准输入中的脱敏对照结果，保存在指定目录下的独立 `receipt-audit.sqlite3`。它不连接服务、不写业务库、不触发重发，也不作发布或账号可用性判断。输入的真实性和来源由取证方负责，工具不验证远端签名。退出码 0 表示导入成功，仍须查看每笔结果。

```sh
python3 -B scripts/receipt_audit.py /path/to/local-audit < observations.json
python3 -B scripts/receipt_audit_test.py
```

每次输入一组 JSON 记录。以下是合成样例。

```json
[{
  "case": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "observed_ms": 1800000000000,
  "intent": "enroll",
  "matches": 1,
  "same_operation": true,
  "same_revision": true,
  "effect": "applied",
  "quota": "unreported",
  "local": "pending"
}]
```

- `case` 为绑定来源、目标、账号、操作及修订组合的稳定摘要，使用 64 位小写十六进制。不要传入原始标识、账号信息、签名或凭据。`observed_ms` 为采样时刻的 Unix 毫秒值。
- `intent` 取 `enroll` 或 `remove`。`matches` 为同一来源及目标内绑定匹配数。`same_operation` 核对操作和意图，`same_revision` 核对接受修订。仅明确的生效或拒绝证据可用 `applied` 或 `rejected`，否则用 `pending` 或 `unknown`。没有记录时匹配标记必须都为 false，结果必须为 `unknown`。
- `quota` 单独记录 `reported`、`unreported`、`uncertain`、`unknown` 或 `n/a`。`local` 只反映本地已有的 `pending`、`applied` 或 `rejected`，不能从远端状态反推。
- `open` 代表缺少终态证据。`remote_only` 只归档远端结论，本地尚未确认。`matched` 表示本地和远端已有一致的写入终态，该对账事项可在审计层结案。`review` 表示存在冲突，保留历史供独立复核。后来出现缺行或回退时重新标记复核。
- 最新一批完全相同的证据可重复导入。历史倒序、同一采样时间内容改变、未知输入字段都会拒绝整批。多次缺行不能证明移出成功。两库独立读取不构成跨库原子快照。
