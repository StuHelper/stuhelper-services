---
type: index
status: Accepted
updated: 2026-12-05
---

# StuHelper 信息查询

更新日期：2026-12-05。

信息查询通过各业务模块的公开接口解析线索和查取记录，由本模块统一检查权限和范围。系统自动记录操作者、时间、查询动作、目标和披露类别。批量预览向发起人回显线索，审计保存线索类型和摘要。

具备全站反馈管理权限的管理员可在分派反馈时查找用户候选。此授权只返回选人所需的基本信息。用户详情与联系方式由独立权限控制。

当前 develop 提供分组查询、审计查询、能力预检和管理端批量预览。宿主按线索类型和业务域注入解析器与提供方，独立维护身份负责到期清理。生产组合及候选功能状态见 [装配与实施状态](docs/development/integration.md#验证与剩余工作)。

- [HTTP 接口定义](contracts/information-query.openapi.json)
- [宿主装配、数据权限与实施状态](docs/development/integration.md)
- [依赖和场景登记](module.yaml)

## 本地检查

从仓库根目录运行统一检查，步骤见 [本地检查](../README.md#本地检查)。修改 OpenAPI 后，在根目录执行 `make generate` 同步 SDK。

项目使用 [AGPL-3.0-only](../LICENSE)。
