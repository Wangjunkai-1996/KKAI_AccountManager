# AUTH 临时不可调度修复：回退准备

本次版本：`20261205T105227Z-temp-unschedulable`；应用提交：`e9f2d271dba3b616b7fdbd050d3f0b73b2b8216f`。

回退目标：`20261204T172816Z-quota-consistency`，来源指纹 `343d9c02c787212ccb2af6772079f9cbf5942af65c6481c4df45f6ba09ccbd78`。
候选验收已使用旧二进制、独立数据库副本完成兼容与受保护降级演练，并核验服务身份的浏览器运行时。正式发布前再次核验旧版在生产服务命名空间中的运行时。

保留 `/opt/openai-login/releases/20261204T172816Z-quota-consistency`、其 Node/driver/smoke 和 SOURCE；保留 `/var/lib/openai-login/backups/accounts-before-20261205T105227Z-temp-unschedulable.db` 及 `workspace-20261205T105227Z-temp-unschedulable/accounts.key`。具体备份权限、完整性与运行时结果以本目录验收 JSON 为准。

禁止自动回退。只有用户明确要求回退后，才重新核对当前 release、在途单次任务和有效配置，再按维护发布脚本的受保护模式处理；不得把数据库备份直接覆盖生产库。旧版必须保持 `image_disabled_direct_accounts_read_only` 的降级保护，不能把本次演练理解为任意配置下直接切回均安全。

本次新增的 temp 清理队列在内存中，现有数据库在途计数不包含其 queued/in-flight 请求。新版回退时须先停止服务并确认请求取消，再核对受影响远端账号当前状态；版本回退不会恢复已经清除的远端临时限制或模型限流。不得仅根据持久任务计数为 0 宣称所有新清理请求均已空闲。
