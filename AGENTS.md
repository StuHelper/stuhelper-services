# 工程约定

更新日期：2026-12-09。

遵循 [StuHelper 根仓工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。本仓库合并维护审核（`moderation`）、通知（`notifications`）、收藏（`favorites`）、信息查询（`informationquery`）与搜索发现（`search`）五个公开业务服务；各服务独占各自的 PostgreSQL 18 schema，共用本仓数据库运行账号与连接池（审计和清理使用独立维护账号）。

## 职责与技术约束

- 每个子服务各自维护 `module.yaml`、`contracts/`、`httpapi/`、子域 Service 与 `postgres/`，统一使用 `pgx/v5` + `sqlc` 与标准迁移工具，服务之间只通过公开接口与公共 Outbox 事件通信。
- **审核与反馈**：按学校范围实时校验权限，反馈收件箱使用全站权限；内容可见状态通过所属模块的公开接口更新。
- **通知与收藏**：目标内容是否可读由来源模块按收件人当前权限实时判断；通知标题参数遵循 [标题目录规则](notifications/docs/spec/notifications.md)；收藏数量上限与频控纳入后台配置中心。
- **信息查询**：按 [装配文档](informationquery/docs/development/integration.md) 校验查询范围并自动记录审计，支持直接输入 QQ 号、学号或手机号检索用户，不附加额外的必填查询理由。
- **搜索发现**：读投影与 inbox 在同一事务写入并按 event ID 去重；榜单缓存时长、热度权重和分页上限纳入后台配置中心；读接口在实时鉴权后返回 `private, no-cache` 与强 `ETag`。
- 修改接口时先改对应子服务的 OpenAPI 文件，在仓库根目录执行 `make generate` 并同步更新 `@stuhelper/sdk`。

## 本地验证

- 正式检查设置 `GOWORK=off`；使用脱敏或合成数据在仓库根目录运行 `bash scripts/check-with-postgres.sh` 验证并发、迁移、权限与契约，并在各子服务 `module.yaml` 的 `scenario_tests` 登记真实测试函数名。
