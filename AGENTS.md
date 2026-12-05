---
type: guide
status: Accepted
updated: 2026-12-05
---

# StuHelper Services 工程约定

遵循 [StuHelper 工作区工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。五个服务各自维护 `module.yaml`、`contracts/`、`sdk/` 和 `postgres/`。服务通过公开接口与事件协作。数据库操作放在所属服务的 `postgres/`，按服务的授权规则使用运行、维护和迁移身份。

审核服务管理审核和反馈，按当前操作和学校范围授权。反馈收件箱使用全站权限。内容的正文及可见状态经所属模块公开接口读取和修改。

通知服务管理站内通知、互动偏好和消费回执。目标模块按收件人的当前权限解析可见性。通知标题参数遵循 [标题目录规则](notifications/docs/spec/notifications.md)。

收藏服务管理收藏回执、收藏夹和活动计数。新增收藏和刷新标题通过目标所属模块的公开接口验证准入和状态。

信息查询按 [装配文档](informationquery/docs/development/integration.md) 处理查询范围、候选和审计。各业务域通过公开接口读取，接收解析后的完整平台账号键。原始线索、材料及完整身份字段仅在授权请求中处理。

搜索服务管理搜索投影、活动日快照、消费回执、排行快照和索引状态，按来源公开端口读取权限和修订。投影与 inbox 在同一事务写入，按来源、类型和事件 ID 去重。

修改 HTTP 接口时先维护各服务的 OpenAPI，再从仓库根目录运行 `make generate`。在对应的 `module.yaml` 的 `scenario_tests` 登记实际测试函数。使用合成或脱敏测试数据，从根目录运行 `bash scripts/check-with-postgres.sh` 核验权限、并发、迁移和契约。Go 命令统一使用 `GOWORK=off`。
