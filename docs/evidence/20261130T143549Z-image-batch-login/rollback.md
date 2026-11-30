# 生图直登版本的降级回滚边界

本轮保留的旧程序为 `20261130T142244Z-inspection-hardening`。它不理解 `direct_image`，因此仅在 **停用生图集成、冻结直登账号写入** 的降级模式下验证可回退。禁止直接使用原生产环境切回旧程序，禁止覆盖业务数据库，禁止自动回滚。

隔离候选演练使用实际旧二进制和迁移后的数据库副本，加入三个无密直登账号（未发送、已安装、旧操作已被更高版本隔离），验证旧 HTTP 资料修改均被阻止；普通无密账号修改成功，输入修订由触发器递增。受保护行的摘要保持一致。停止旧进程后显式解除屏障，新程序重新打开同一副本成功。证据见 `CANDIDATE_ACCEPTANCE.json` 的 `rollback_compatibility`，不是仅凭 ready 判断。

本次没有在生产安装屏障或停用生图集成。未来只有用户明确要求回滚才执行以下流程：

1. 再次发现当前程序、数据库和有效配置，保存证据；停止服务，确认进程退出，使用本版 `auth-deploy-release.py` 的 `counts/assert_idle` 以及发布 runner 的 unknown import、unresolved delivery 检查，所有在途及未确认写入均归零。创建新的 SQLite/key 备份。
2. 在停止状态调用归档 `operations/auth_image_rollback.py` 的 `prepare(database, old_binary, full_idle_check)`，绑定实际旧二进制 SHA-256。函数安装 15 个具名 ABORT 触发器及摘要回执，拒绝直登账号、登录记录、绑定、任务和生图资料修复的修改。不得手动删改相关行以通过门禁。
3. 为旧服务配置临时 systemd drop-in，用 `UnsetEnvironment=` 明确移除 `OPENAI_LOGIN_IMAGE_URL`、`OPENAI_LOGIN_IMAGE_KEY_FILE`、`OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE`、`OPENAI_LOGIN_IMAGE_TARGET_INSTANCE`、`OPENAI_LOGIN_IMAGE_ALLOWED_HOST`。核对没有命令行覆盖；daemon-reload 后才原子切换并启动旧程序。检查实际进程环境、二进制、DB、守卫摘要、管理员边界、浏览器及服务/巡检/错误窗口。
4. 此模式不执行任何生图供应后台任务，直登账号在 AUTH 中只读；生图目标已安装的凭据和管理版本保留。不能把它描述为旧版本全功能回退。
5. 再升级时停止旧服务并重复完整在途门禁，调用 `release(database, expected_old_sha256, full_idle_check)` 显式解除完整且摘要不变的屏障。只有新程序被选中后才移除临时 drop-in、恢复生图配置并启动。屏障缺失、被修改或版本不匹配必须诊断，不能绕过。

`prepare/release` 是受控操作函数，`full_idle_check` 必须是真实完整门禁，不能传入空函数。两者不会自动切换版本、修改 systemd 或恢复旧数据库。正式发布后的再回退必须重新取得当时状态，不能复用本次在途为零的快照。
