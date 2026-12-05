---
type: development
status: Accepted
updated: 2026-12-02
---

# 收藏验证记录

## 已实现

查询、写入回执和导出使用规范目标 ID。批量操作核对每条收藏的修订。Backend 装配目标可见性和活动投递，资料下线或撤权时只导出收藏快照。

## 已验证

隔离 PostgreSQL 用例覆盖别名数据迁移、批量修订冲突、并发写入、幂等重放及导出分页。Backend 与 Favorites、Resources 的候选组合验证资料撤权、下线、封禁和模块停用时继续保留收藏快照。

测试入口见 [模块清单](../../module.yaml)。正式源码组合以 StuHelper 发行附件为准。 [StuHelper Releases](https://github.com/StuHelper/stuhelper/releases)

## 待验证

候选发行后，以实际账号验证收藏、移动、移除及撤权后的导出。Web 按提供方版本和提交同步契约快照。
