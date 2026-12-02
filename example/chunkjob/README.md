# 停止 / 重启可收敛状态链 —— 分块作业样例与验证

本目录是一个可重复执行的端到端样例，验证 `gobatch` 在「停止 → 重启」链路上的
一致性。它使用本地 MySQL（按 `sql/schema_mysql.sql` 建框架元数据表）跑一个
分块（chunk-oriented）作业，覆盖四类场景，并对数据库中的作业状态、步骤状态、
计数与上下文、以及实际处理的数据范围做断言。

## 一、被修复的问题（原实现的不可靠点）

1. **停止标记会被覆盖**：`Stop` 只是把内存对象改成 `STOPPING` 后做普通更新；
   正在运行的步骤随后一次普通 `save` 就可能用旧版本号/旧状态把行写回，终态不稳定。
2. **重复停止静默成功**：按执行编号停止完全不校验状态；按名称停止的条件还有
   运算符优先级 bug（`&&` 优先于 `||`）且存在空指针风险。
3. **重启计数清零**：`execStep` 重建步骤执行时只合并上下文，不延续
   read/write/filter/commit 计数；并且把非 COMPLETED 的步骤一律改写成 FAILED，
   停止的步骤无法以 STOPPED 身份被重启接续。
4. **共享步骤上下文只插不更**：重启复用 `BATCH_STEP_CONTEXT` 行，但
   `saveStepContexts` 对已存在的 id 什么都不做，新位置无法持久化。
5. **分块过滤会重复/漏处理**：`doChunk` 边遍历边用切片位移删除被过滤元素，
   循环下标继续前移，导致后面的元素被跳过、前面的元素被重复处理（样例以主键
   冲突的方式把它稳定暴露出来）。`skipItems` 跨 chunk 不清理，过滤计数会累计放大。

## 二、收敛状态链的设计

### 状态机（`status/status.go`）

```
STARTING ──► STARTED ──► STOPPING ──► STOPPED   （停止链，单向不可逆）
   │           │  └──────────────► STOPPED
   │           ├──────────────► COMPLETED / FAILED
STOPPED / COMPLETED / FAILED / UNKNOWN 为终态，禁止任何迁出
```

- `IsStoppable()`：只有 `STARTING/STARTED` 可停止；`STOPPING` 再次停止直接报错，
  因此「重复停止」与「停止已结束/从未运行的作业」都返回明确错误。
- `CanTransitionTo()`：终态不可变、`STOPPING` 只能前进到 `STOPPED`、不允许回退到
  `STARTING/STARTED`。所有作业/步骤写库前都用它校验，迟到的旧写入无法“复活”终态。

### 原子化的停止（`repository.go`）

- `requestJobStop` 用一条**条件 UPDATE** 完成「判定 + 写入」：
  `... WHERE JOB_EXECUTION_ID=? AND STATUS IN ('STARTING','STARTED')`。
  影响行数为 0 即说明当前不可停止，重读取实际状态并返回 `illegal_state` 错误。
  停止与步骤保存并发时，数据库行锁把这两个写串行化，结果确定。
- `markJobStopped` / `markStepStopped` 同样是条件 UPDATE，只允许
  `STARTING/STARTED(/STOPPING)` → `STOPPED`，终态稳定。
- 普通的 `saveJobExecution` / `saveStepExecution` 更新前先重读持久行并套用状态机；
  非法迁移被拒绝（`ErrCodeIllegalState`），同时把内存对象对齐到持久终态，避免进程内
  逻辑继续使用旧状态。乐观锁版本号继续保留，并发写冲突返回 `concurrency`。
- `checkJobStopping` 不再依赖脆弱的「版本号不一致」启发式，而是直接读持久状态，
  `STOPPING/STOPPED` 都能中断正在跑的步骤。

### 运行侧（`job.go` / `step.go` / `execution.go`）

- 步骤循环在每个 chunk 开始前检查停止标记，停止后不再发起新写入；已在事务中的
  chunk 正常提交或回滚，提交边界即恢复边界。
- 停止信号（`ErrCodeStop`）在 step / job 各层原样传播，步骤与作业最终都落为
  `STOPPED`，不会再被 `finish()` 或 `execStep` 改写成 FAILED。
- 作业收尾若发现自己的保存被停止流程拒绝，会调用 `convergeStoppedJob` 兜底，
  保证 `STOPPING` 不会悬挂，最终一定收敛到 `STOPPED`。
- 重启时：已 COMPLETED 的步骤直接跳过；未完成步骤沿用上一次的
  `BATCH_STEP_CONTEXT`（reader key 列表）与执行上下文（current index），并把
  read/write/filter/commit 等计数**继承续算**而不是清零。共享 context 行改为
  upsert，新位置每次保存都持久化。
- 重启前校验上一次执行不得处于 `STARTING/STARTED/STOPPING/UNKNOWN`，其步骤也不得
  仍在运行——这就把「重启与上一次执行收尾交错」挡在门外，两个执行不会同时拥有同一
  步骤上下文。

### 分块正确性（`step.go`）

- 先收集被过滤下标、再按下标倒序删除，杜绝切片位移导致的重复/漏处理。
- 每个 chunk 重置 `skipItems`；`ReadCount` 计入该 chunk 读到的全部条目（含被过滤），
  恒有 `read = write + filter`，且 `read = commit_count × chunk_size`（满块时）。

## 三、样例作业

- 数据源 `demo_source_item`（100 条，按固定间隔打过滤标记），结果表
  `demo_processed_item`，**主键唯一且不用 INSERT IGNORE**：一旦处理范围重叠，
  主键冲突会让作业直接失败，重复处理无法被静默吞掉。
- `sourceItemReader` 实现 `ItemReader`：`ReadKeys` 的 key 列表存入共享 StepContext，
  重启后从持久化的 `current.index` 继续；`itemProcessor` 过滤标记行；`itemWriter`
  在 chunk 事务内插入结果。
- `barrierWriter` / `slowWriter` 用来把「停止与保存并发」做成确定性时序，而不是靠
  运气撞并发。

## 四、四个验证场景（`main.go`）

| 场景 | 关键断言 |
| --- | --- |
| `normal_completion` | 作业/步骤 COMPLETED；6 次提交、read=30、filter=6、write=24；结果表与期望集合完全一致 |
| `stop_and_restart` | 运行中停止 → 作业与步骤稳定 STOPPED；重复停止报错；重启后旧步骤保持 STOPPED、新步骤 COMPLETED；计数从停止点续算到 100；reader index=100；处理范围与停止前衔接、无缺失无重复 |
| `duplicate_and_invalid_stop` | 从未运行 / 已 COMPLETED / 未知名称 / 未知执行编号的停止全部明确报错；重启已完成作业时跳过已完成步骤、不产生新步骤执行、不重复写数据 |
| `concurrent_stop_and_save` | 在 chunk 写入进行中停止：接受首次停止、拒绝 STOPPING 期间的二次停止与重启；释放后作业/步骤收敛 STOPPED 且不再漂移；计数与结果表行数一致；随后重启处理范围无缝衔接 |

## 五、可重复执行的验证方式

最简单（推荐，容器与库全部自动重建）：

```bash
cd example/chunkjob
./run_verification.sh
```

脚本会：删除并重建本地 MySQL 8.4 容器（端口 13306，`--sql-mode=""` 以兼容
schema 里的零日期默认值）→ 加载 `sql/schema_mysql.sql` 与 `sql/demo_schema.sql`
→ 跑框架单元测试 → 跑四个场景。脚本幂等，可随时重复执行，退出码非 0 即有断言失败。

手动分步执行：

```bash
# 1. 起库
docker run -d --name gobatch-mysql -e MYSQL_ROOT_PASSWORD=gobatch \
  -e MYSQL_DATABASE=gobatch -p 13306:3306 mysql:8.4 --sql-mode=""
# 2. 建表
docker exec -i gobatch-mysql mysql -uroot -pgobatch gobatch < ../../sql/schema_mysql.sql
docker exec -i gobatch-mysql mysql -uroot -pgobatch gobatch < sql/demo_schema.sql
# 3. 单元测试 + 场景验证
( cd ../.. && go test ./... )
go run .
# 仅追踪读写顺序的小工具：go run . debug
```

连接串可用环境变量覆盖：`GOBATCH_DSN`（默认
`root:gobatch@tcp(127.0.0.1:13306)/gobatch?parseTime=true&loc=Local`）。

每次场景运行前程序会清空业务表与全部 `BATCH_*` 元数据，因此同一库内连续运行互不干扰。
