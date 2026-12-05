---
type: index
status: Accepted
updated: 2026-11-21
---

# StuHelper Search

search 提供学校、课程、教师、评价和学习资料检索，热门课程、教师和资料排行，以及本人投票查询。backend 通过可信身份和来源模块的公开接口装配查询，并接收来源事件维护投影。

HTTP 接口采用 OpenAPI 0.4.0，Go 和 TypeScript SDK 位于 [sdk](sdk)。HTTP、内容事件和活动事件的定义位于 [contracts](contracts)。

- [搜索与热门发现规格](docs/spec/search.md)说明排序、分页、当前权限和投影规则。
- [装配指南](docs/guide/integration.md)说明来源端口、数据库权限和事件投递。
- [实施状态](docs/development/implementation.md)记录场景覆盖、生产启用情况和待验证事项。

从仓库根目录运行统一检查，步骤见 [本地检查](../README.md#本地检查)。修改 OpenAPI 后，在根目录运行 `make generate`。
