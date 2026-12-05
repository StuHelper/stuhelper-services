---
type: index
status: Accepted
updated: 2026-12-02
---

# StuHelper Notifications

更新日期：2026-12-02。

站内通知模块拥有通知条目、互动偏好和投递去重数据。来源模块通过公开 Go Consumer 投递，用户通过 HTTP API 访问本人通知。见 [通知规格](docs/spec/notifications.md)、[OpenAPI](contracts/notifications.openapi.json) 和 [模块清单](module.yaml)。

## 本地检查

安装 `.go-version`、`.node-version` 和 `package.json` 指定的工具链及 PostgreSQL，以普通用户执行：

```bash
make setup
bash scripts/check-with-postgres.sh
```

脚本在独立 Unix socket 上启动临时 PostgreSQL，执行 `make check` 并在退出时清理。通过 `STUHELPER_TEST_PG_BIN` 可指定 PostgreSQL 程序目录。直接运行 `make check` 时，`STUHELPER_NOTIFICATIONS_TEST_DSN` 必须指向隔离测试服务器。

检查使用 `GOWORK=off`，覆盖生成一致性、仓库规则、文档、SQL 边界、场景登记、Go race 测试、构建和工作流配置。修改 OpenAPI 后执行 `make generate` 同步 SDK。需要暂存区检查时执行 `pnpm run hooks`。

## Backend 装配

1. 用迁移身份调用 `postgres.Migrate(ctx, db)`，在事务内更新 `notifications` schema。先核对历史已读数据及回执关联。见 [通知迁移](docs/spec/notifications.md#通知保留与迁移)和[回执迁移](docs/spec/notifications.md#回执保留与迁移)。
2. 以独立运行身份构造 `postgres.Repository` 并调用 `CheckRuntime`。调用方通过 `notifications.UnavailableReason(err)` 读取脱敏原因。宿主管理连接池、请求超时、健康检查和关闭过程。
3. 调用 `notifications.New(repo, resolver, config, clock)`。宿主按收件人权限解析目标，使用 `BatchResolver` 一次解析本页去重后的目标和标题。只实现 `Resolver` 时最多顺序发起 100 次调用。解析器应响应上下文取消，宿主设置请求总超时。
4. 按契约挂载 `httpapi.Handler`。宿主的 `Authenticate` 回调提供稳定用户标识，Cookie 认证同时执行 CSRF 防护。见 [HTTP 操作](docs/spec/notifications.md#http-操作)。
5. 在 relay 中注入 `notifications.Consumer`。按标题目录映射事件，保留来源身份和修订，将同一事件的全部收件人一起提交。消费成功后确认来源 outbox。见 [事件消费](docs/spec/notifications.md#事件消费)。
6. 宿主周期调用 `Service.Cleanup` 和 `Repository.PruneInboxDetails`，每次分别处理一批通知条目和投递详情。停止服务时取消任务并等待退出。
7. 业务账号注销调用 `Service.CloseAccount(ctx, owner, closureID)`，原子删除个人通知、偏好并写入关闭记录。宿主使用实际完成时间调用 `Repository.RecordClosureCompletion`，并周期调用 `Repository.PruneClosureMarkers`。

### 数据库授权

| 身份 | 权限 |
| --- | --- |
| 运行 | schema `USAGE`，`items`、`preferences` 的 `SELECT`、`INSERT`、`UPDATE`、`DELETE` |
| 运行 | `revisions` 的 `SELECT`、`INSERT`、`UPDATE` |
| 运行 | `inbox`、`closed_owners`、`like_subjects` 的 `SELECT`、`INSERT` |
| 运行 | 对 `prune_inbox_details(integer)`、`mark_closure_completed(text,text,timestamptz)`、`prune_closure_markers(integer)` 具有 `EXECUTE` 权限 |
| 迁移 | 管理本模块 schema 与迁移对象 |

`CheckRuntime` 拒绝可提权、可在本模块 schema 建对象、拥有 schema 或表的运行身份，并检查去重记录和关闭记录的修改权限。迁移连接由部署工具管理。

### 配置

Backend 使用 `read_retention_seconds` 和 `unread_retention_seconds` 配置各自期限。下表列出模块的 Go `Config` 字段。

| 字段 | 条件与用途 |
| --- | --- |
| `ReadRetention` | 大于零且最多 180 日，从首次标为已读起算 |
| `UnreadRetention` | 大于零且最多 365 日，从创建起算 |
| `AggregationWindow` | 正时长且不超过 `UnreadRetention`，限制互动聚合窗口 |
| `CleanupBatch` | 1 至 10000，每批清理条数上限 |
| `ResolveTimeout` | 正时长，限制每次目标解析调用 |
| `Diagnostics` | 可选回调，接收脱敏操作名与固定原因码 |
| `Observer` | 可选观察接口，接收消费、目标解析和清理的汇总指标 |

## 实施与验证

当前部署的源码、版本与能力见 [Backend 运行版本](https://github.com/StuHelper/stuhelper-backend/blob/develop/README.md)。消费方按锁定的提供方源码生成 SDK。

通知条目按已读与未读分别到期。站内互动设置提供已接入的回复通知，评价赞同暂不触发点赞通知。正式 Backend 同时装配投递和收件箱，因此要求会话服务可用。独立宿主可按模块清单只使用投递能力。

PostgreSQL 场景覆盖旧表迁移、独立保留期限、主动删除、并发清理和失败重试。见 [场景登记](docs/spec/notifications.md#验收场景)。

部署候选组合后，核验通知清除、关闭标记到期和投递详情清理。首次执行点赞去重迁移前，根据既有回执和来源记录核对去重事实。

邮件、QQ、客户端推送、免打扰及提醒提前量仍待实现和验证。
