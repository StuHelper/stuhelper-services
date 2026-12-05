---
type: index
status: Accepted
updated: 2026-12-05
---

# StuHelper Services

StuHelper 的公共支撑服务共用一个 Go module `github.com/StuHelper/stuhelper-services`。各服务分别维护模块清单、公开契约、SDK 和 PostgreSQL 迁移及角色授权。

| Go 包目录 | 服务 | 模块清单 |
| --- | --- | --- |
| `moderation` | [内容审核、投诉与反馈](moderation/README.md) | [moderation](moderation/module.yaml) |
| `notifications` | [站内通知与通知消费](notifications/README.md) | [notifications](notifications/module.yaml) |
| `favorites` | [收藏、收藏夹与活动计数](favorites/README.md) | [favorites](favorites/module.yaml) |
| `informationquery` | [信息查询与审计](informationquery/README.md) | [information-query](informationquery/module.yaml) |
| `search` | [搜索、活动投影与热门排行](search/README.md) | [search](search/module.yaml) |

## 本地检查

按根目录的 `.go-version`、`.node-version` 和 `package.json` 安装工具链。使用普通用户从仓库根目录执行以下命令。

```sh
make setup
bash scripts/check-with-postgres.sh
```

检查脚本启动一个仅监听 Unix socket 的临时 PostgreSQL 实例，使用内建的 `C.UTF-8` locale。脚本将五个服务的测试 DSN 指向该实例，退出时清理。可用 `STUHELPER_TEST_PG_BIN` 指定 PostgreSQL 二进制目录。

脚本默认运行 `make check`，也可以接收一条在隔离实例中运行的命令。

```sh
bash scripts/check-with-postgres.sh sh -ec 'cd search && GOWORK=off go test -race ./...'
```

根仓检查覆盖生成一致性、仓库规则、模块清单与场景测试引用、文档、Go 格式检查、静态检查、竞态测试、构建和工作流。Go 命令使用 `GOWORK=off`。

在根目录运行 `make generate`，从五份 OpenAPI 契约生成 Go 和 TypeScript SDK。运行 `make check-generated` 可逐字节比较生成结果。运行 `pnpm run hooks` 安装暂存区检查钩子。
