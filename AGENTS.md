# 工程约定

更新日期：2026-12-09。

遵循 [StuHelper 根仓工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。本高内聚合仓统一维护审核（`moderation`）、通知（`notifications`）、收藏（`favorites`）、信息查询（`informationquery`）与搜索发现（`search`）五个公开业务服务，各服务独占 PostgreSQL 18 schema 并共享本仓运行账号与连接池（审计与清理走独立维护账号）。

## 专属边界与约束

- 每个服务独立维护 `module.yaml`、`contracts/`、`httpapi/`、子域 Service 与 `postgres/`，按 `pgx/v5` + `sqlc` + 标准迁移工具实现，服务间只经公开端口与标准 Outbox 事件协作。
- **审核与反馈**：按学校范围实时授权，反馈收件箱使用全站权限；内容可见状态经所属模块公开接口修改。
- **通知与收藏**：目标可见性与准入由来源模块按收件人当前权限实时裁决；通知标题参数遵循 [标题目录规则](notifications/docs/spec/notifications.md)；收藏上限与频控纳入动态配置中心。
- **信息查询**：按 [装配文档](informationquery/docs/development/integration.md) 执行范围核验、候选检索与自动审计，支持直接输入 QQ 号、学号、手机号查到用户，不要求无关的必填查询理由；原始敏感线索仅在获准请求中处理。
- **搜索发现**：投影与 inbox 在同一事务写入并按 event ID 去重；榜单 TTL、热度权重与分页阈值纳入动态配置中心；读接口在实时鉴权后支持 `private, no-cache` + 强 `ETag` 协商。
- 改接口先改对应服务的 OpenAPI，从仓库根目录执行 `make generate` 并同步 `@stuhelper/sdk`。

## 本地验证

- 正式检查设置 `GOWORK=off`；使用脱敏/合成数据从仓库根目录执行 `bash scripts/check-with-postgres.sh` 验证并发、迁移、权限与契约，并在各服务 `module.yaml` 的 `scenario_tests` 登记真实测试函数名。
