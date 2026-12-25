# 栖盘业务修复报告

本次按[原核查清单](business-review.md)的 12 项逐项修改。基线为 Go `disk@a4e7413`、Java `disk-java@cb5cb82`，本报告随两端修复代码提交，记录修复与验证结果。没有改数据库表结构，也没有连接现有业务数据库或部署上线。

## 结果与使用影响

- 恢复历史版本会保留刚自动保存的正文。两版每个文件保留最近 50 条版本记录，包括上传、手动保存、恢复及恢复前补存的快照。恢复到当前内容不会产生重复记录。
- **Java 的保留策略有变化。** 旧版可能已有超过 50 条的文件。新版追加新版本时会裁剪该文件的超限记录，无其他引用的内容可能进入物理清理队列。本次没有对存量库执行裁剪。上线前应先核对超限文件并备份需要保留的历史。
- **单独回收的子项保留独立恢复权。** 例如先删除文件 X，再删除父目录并彻底清理父目录，X 留在回收站，继续占用配额。恢复时原目录已不存在，X 回到根目录。同名冲突仍按现有规则处理。Go 旧版会连同 X 一起彻底删除。
- 每次下载在使用缓存前会查当前逻辑文件，缓存命中时仍可省去物理对象查询。这增加了一次轻量数据库读取。同一用户的相关写事务通过用户行锁协调，文件传输留在事务外。尚未测量高并发下的耗时变化。

## 12 项修复对照

| 编号 | 业务 | 实施内容 | 主要验证 |
|---|---|---|---|
| 1 | 恢复历史版本 | Go、Java 在事务中检查当前快照，必要时先补存，再记录恢复操作。两份离线演示同步调整 | 两端 MySQL 和演示均覆盖 A 上传、B 自动保存、恢复 A 后找回 B |
| 2 | Java 改名和移动 | 文件及目录改为按列更新，限制所属用户、ID、有效状态，检查影响行数。软删除也只写删除相关字段 | SQL 验证改名和移动后正文引用不变，未对每种交错时序做压测 |
| 3 | Java 回收站恢复 | 对文件、目录和子项显式清空 `trash_id` 与 `deleted_at`，同时重置 `deletion_key` | MySQL 验证整树恢复后三列一致、回收站记录移除 |
| 4 | Java 重复清理和退额 | 恢复、手动清理、定时清理共用用户锁和条目锁。按用户、条目、资源 ID 与删除状态有条件地删除，失败整笔回滚 | MySQL 双线程清理同一条目只退一次额度，恢复后再次清理会失败 |
| 5 | 目录永久删除 | Java 按真实父子关系从叶子向上删除。两端只处理当前条目，独立回收的子项保留原位置记录，解除对旧父目录的外键依赖 | MySQL 验证旧子目录挂在较新的父目录、独立文件及独立子树恢复。演示验证删除后额度正确 |
| 6 | 上传期间删除目录 | Java 普通上传和秒传在提交事务内重新查目录，Go 秒传先获得用户锁后再查目录 | Java 模拟上传后目录失效，验证释放预扣并删除候选对象。Go MySQL 验证目录入站后拒绝秒传 |
| 7 | 下载缓存 | Go 删除目录提交后批量清子文件缓存。两端以数据库中的文件状态、名称和物理 ID 为准，旧缓存不能直接决定下载结果 | Go 模拟两个实例的缓存和旧链接，Java 验证缓存正文引用过期时回源 |
| 8 | Java 并发移动目录 | 读父链之前先获得用户锁，父链和子树遍历增加循环检查 | MySQL 两个同级目录并发互移，仅一个操作成功，仍能从根目录到达 |
| 9 | 清理消息 | 两版按各自事件类型领取任务。载荷解析兼容两种字段风格。无效任务重试，Go 不再把缺少有效键的任务直接标为成功 | Go MySQL 验证领取范围，两端单测验证缺键和外来类型，Go 验证两种消息字段 |
| 10 | 版本上限 | Java 对齐 Go 的 50 条上限，裁剪后重新检查物理引用。重复恢复同一内容保持幂等 | Go 原有保留用例、Java MySQL 共享内容与上限用例、离线演示连续保存验证 |
| 11 | 注册与登录 | 新注册按 2 至 64 个 Unicode 码点校验用户名，密码至少 8 个码点且最多 72 字节。Java 登录移除新注册的最小长度要求，兼容旧账号 | Go 长中文名、Java 表情符号和密码边界测试。旧账号登录未用生产账号验证 |
| 12 | 文件名搜索 | Go 对 `%`、`_` 和转义字符作字面值处理，分页和计数用同一条件 | MySQL 验证 `a_b` 不匹配 `axb`，`100%` 不匹配 `1000` |

## 测试记录

| 检查 | 结果与方法 |
|---|---|
| Go 1.26.6 默认测试 | `go test -count=1 -json ./...` 通过。94 个顶层测试通过，含子测试共 246 个通过，另有 41 个环境相关用例跳过 |
| Go MySQL 补测 | 上述跳过项中 40 个数据库用例在独立 MySQL 8.0.42 上全部通过。Docker 未启动，用临时 Go overlay 仅替换测试启动数据库的方式，保留原迁移和业务代码。剩余 1 个 C++ 服务互操作用例未运行 |
| Java 21 | Maven 离线构建测试 69 个通过，0 失败，0 跳过。公共模块 14、存储 1、核心 48、网关 6。因 protoc 对中文路径解析异常，使用英文路径临时副本 |
| Java MySQL 补测 | 将 7 个 H2 文件生命周期用例的临时副本切换为 MySQL 8.0.42，使用项目建表 SQL，7 个全部通过。属于重复验证，不计入 69 之外的新用例 |
| 两份前端 | 各自 `npm run test:unit` 4 个通过，`npm run build` 通过。Vite 提示 CodeEditor 产物约 810 kB，超过 550 kB 提示阈值。另外用 Node 调用两份演示 API 验证自动保存、恢复、版本裁剪、永久删除、额度与独立恢复 |
| 变更检查 | 两个仓库 `git diff --check` 通过，Go 改动已使用 gofmt 格式化 |

主要回归用例见 [Go 数据库测试](https://github.com/hualiuli158-a11y/disk/blob/master/backend/internal/repository/lifecycle_mysql_integration_test.go)、[Go 缓存测试](https://github.com/hualiuli158-a11y/disk/blob/master/backend/internal/service/download_state_test.go)、[Go 消息测试](https://github.com/hualiuli158-a11y/disk/blob/master/backend/internal/outbox/relay_test.go)、[Java 生命周期 SQL 测试](https://github.com/hualiuli158-a11y/disk-java/blob/main/disk-core/src/test/java/com/disk/core/service/FileLifecycleSqlTest.java)、[Java 上传及缓存测试](https://github.com/hualiuli158-a11y/disk-java/blob/main/disk-core/src/test/java/com/disk/core/service/FileServiceTest.java)。

## 上线前需要核对

1. **历史数据**　修复阻止新操作继续遗留删除标记，旧库残留的标记、历史退额误差或已经丢失的正文不会自动恢复。下方查询仅用于核对，不能把所有结果直接批量更新。
2. **双版本切换**　Go 领取 `STORAGE_CLEANUP`，Java 领取 `DELETE_STORAGE_OBJECT`。切换前要核对旧版待处理及失败事件，待旧中继完成或逐项确认后再停用。过去已误标成功的任务仍需按实际引用和对象清单核查。对象前缀仍分别为 `objects/` 和 `blobs/`。
3. **消息中间件**　数据库任务已按类型隔离。两端默认 RabbitMQ 主队列同名，死信交换机名称不同，共用同一个虚拟主机时可能出现队列声明冲突。当前未修改既有 Broker 配置。尚未执行真实 RabbitMQ、Redis 集群、C++ 节点的端到端测试，也未运行浏览器全流程或性能压测。

### 只读核对 SQL

以下查询给出需要关注的历史版本规模、疑似恢复残留和清理任务积压。未对业务库执行。

```sql
SELECT file_id, COUNT(*) AS version_count
FROM file_versions
GROUP BY file_id HAVING COUNT(*) > 50
ORDER BY version_count DESC;

SELECT 'file' AS kind, id, user_id, trash_id, deleted_at
FROM files
WHERE deletion_key = '' AND (trash_id IS NOT NULL OR deleted_at IS NOT NULL)
UNION ALL
SELECT 'folder', id, user_id, trash_id, deleted_at
FROM folders
WHERE deletion_key = '' AND (trash_id IS NOT NULL OR deleted_at IS NOT NULL);

SELECT event_type, status, COUNT(*) AS total
FROM outbox_events
WHERE status IN ('PENDING', 'FAILED')
GROUP BY event_type, status;
```
