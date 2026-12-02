# 可靠围棋匹配流程 · 实现与验证说明

本目录给出一套**可重放、可恢复**的匹配收敛实现，覆盖题目要求的完整链路：

```
入队(幂等) → 配对(FIFO) → 单事务建局+删双方排队记录+写通知 outbox
          → 提交后推送 matchCompleted → 客户端订阅/重连按游标补投
          → 进程重启后从持久化快照恢复，已建对局不被再次配对
```

实现**零运行时第三方依赖**（仅用 Node 内置模块），在 Node `v20.19.5` 与 `v24.19.0` 下均验证通过。

---

## 1. 代码地图

| 文件 | 职责 |
| --- | --- |
| `matchmaking/store.js` | 事务存储：undo-log 事务（失败整体回滚）、`(queueId,userId)` 唯一活跃键、条件认领（`queued→claiming`）、对局表与用户活跃对局索引、通知/outbox 日志（全局 `seq` + 每用户 `userSeq`）；`MemoryStore` 与 `PersistentStore`（临时文件 + `fsync` + 原子 rename 快照，供重启验证） |
| `matchmaking/hub.js` | `SubscriptionHub` / `Channel`：按用户 fan-out；每通道单调游标去重；**`offer()` 是唯一写路径**，关闭通道拒绝写入，sink 抛错或返回 `false` 自动关闭并摘除；`NotificationDispatcher`  outbox 重试 |
| `matchmaking/service.js` | `MatchmakingService`：幂等 `enqueue`、`tick` 配对轮（进程内互斥 + 每对独立事务 + 单对失败隔离）、`_finalizePair` 原子提交、`subscribe`（先注册后回放）、`flushNotifications`、`recover`、定时循环、故障注入点 |
| `matchmaking/http-server.js` | 零依赖 HTTP + SSE 传输：`POST /api/enqueue|cancel|tick|recover`、`GET /api/state`、`GET /api/events`（支持 `Last-Event-ID` 头 / `?lastEventId=`），含心跳与断链清理 |
| `matchmaking/public/index.html` | 免构建的人工验证台：四个用户卡片，可入队、订阅 SSE、断开、看事件与对局横幅 |
| `matchmaking/socketio-adapter.js` | 把同一 service 挂到现有 socket.io（v2）上的适配层：`matchmaking:enqueue/subscribe/unsubscribe`，下发 `matchCompleted`；断开即关通道 |
| `matchmaking/socketio-server.js` | socket.io 参考启动入口（需已安装 `socket.io`，仓库 `package.json` 已声明） |
| `test/*.test.js` | `node:test` 自动化套件，共 **35** 个用例 |
| `scripts/run-tests.js` | 跨平台测试入口（枚举 `test/*.test.js` 并 spawn `node --test`） |
| `examples/demo.js` | 自造样例叙事脚本，**92** 条断言，覆盖三大情形 + 重启 |
| `examples/e2e-sse.js` | 真实回环 TCP 的 HTTP/SSE 端到端样例，**16** 条断言 |

## 2. 收敛规则（为什么不会重复配对 / 留半成品 / 丢通知）

### 2.1 重复入队只返回同一条记录

- 排队记录的活跃身份是唯一键 `activeKey = queueId + '\0' + userId`，存储层对该键维护唯一索引；
- `enqueue` 先做一次事务外读，命中直接返回原记录（`duplicated:true`，不改写任何字段）；
- 未命中则在事务内**再查一次**再插入；若两个并发提交同时插入，唯一约束抛 `UNIQUE_VIOLATION`，service 捕获后回读获胜记录返回。
- 因此“同一用户在同一队列最多一条有效记录”由应用逻辑 + 存储约束双重保证，重复提交幂等。

### 2.2 一次匹配 = 一个原子事务

每一对用户的收尾在**一个事务** `_finalizePair` 内完成，步骤顺序：

1. 重新读取两条排队记录并校验仍为 `queued`（tick 列表可能过期）；
2. 防御性检查双方是否已有 `negotiating/playing` 对局（重启/脏状态兜底）；
3. 条件认领：`claimQueueEntry` 仅当状态为 `queued` 才置 `claiming`；
4. 插入**唯一一盘** `status:'negotiating'` 的对局（带 `attemptId`）；
5. **硬删除两条排队记录**（同一事务，同时消失）；
6. 插入两条 `matchCompleted` 通知（outbox + 持久事件日志，各带 per-user 单调 `userSeq` 与 `gameId`）；
7. 事务提交。

`Transaction` 对每次写操作记录补偿动作，回调中任一步抛错（包括注入的“建局失败/删记录失败/提交失败”）都按逆序回滚：对局不存在、排队记录原样保留且状态恢复 `queued`、通知不存在。`PersistentStore` 的快照写入位于提交边界：快照失败也会回滚内存事务，且快照走 `tmp + fsync + rename` 原子替换，磁盘上永远是上一个完整提交。

配对轮之间用 Promise 链串行化（同一进程不会并发 tick）；不同进程/定时器的竞争由事务内的条件认领与唯一约束兜底。单个配对失败被捕获进 `errors`，**不影响同轮其他对**，失败对下一轮自然重试——因为它们的记录从未离开队列。

### 2.3 通知：事务性 outbox + 游标订阅 + 重连补投

- 两条通知与对局/删队在**同一事务**落库，所以“对局已建但通知行缺失”在提交后不可能发生；
- 提交后 `NotificationDispatcher.flush()` 把 `pending` 通知 fan-out 给在线通道；推送失败只记录 `attempts/lastError` 并保留 `pending`，可重试，**不影响已提交的匹配**；
- `subscribe(userId, {lastEventId})` 的顺序是：**先注册 Channel，再按游标回放持久日志**。注册与回放都在同一个同步执行段内，不存在“回放完才订阅”的缺口；
- 每个 Channel 维护 `cursorUserSeq`，`offer()` 对 `userSeq <= cursor` 的事件返回 `duplicate` 并丢弃。于是“历史回放”与“实时推送”重叠、flush 重试、断线重连，都不会让同一订阅 epoch 收到重复事件；客户端再按事件 `id` 去重形成第二道防线；
- 客户端重连时带 SSE `Last-Event-ID`（即通知 id），服务端解析出 `userSeq` 后只回放其后的事件；游标未知/丢失则全量回放，客户端按 id 去重——这就是“未完成的通知在重新订阅时补上”。

> 与“数据库通知（如 Postgres `LISTEN/NOTIFY`）短暂中断”的对应关系：`NOTIFY` 只充当“有新 outbox 行”的唤醒信号，**真相源是 outbox 表本身**。通知中断期间已提交的事件不会丢；调度器重试 flush、客户端重连回放、启动 `recover()` 三处都会从日志补齐。换成真实数据库时，把 `MemoryStore/PersistentStore` 换成一张 `queue_entries`（`UNIQUE(queue_id,user_id) WHERE status='queued'`）、`games`、`match_notifications` 表，匹配收尾用 `BEGIN … SELECT … FOR UPDATE … INSERT game … DELETE queue … INSERT notifications … COMMIT`，即可得到完全相同的收敛语义。

### 2.4 订阅方断开后不写已关闭通道

- `Channel.offer` 是所有写入的唯一入口：开头检查 `closed`；自定义 sink（SSE `res.write` / socket.io `socket.emit`）返回 `false` 或抛错时，通道立即 `close()` 并通过 `onClose` 从 hub 摘除；
- SSE 传输在 `req 'close'/'aborted'` 与 `res 'close'` 时幂等 teardown：置 `closed`、清心跳定时器、关闭通道；`writeFrame` 在 `closed/writableEnded/destroyed` 时直接拒绝写入；
- socket.io 适配层在 `socket 'disconnect'` 时关闭通道，且 `send` 内再次检查 `socket.connected`，双重保险。

### 2.5 重启恢复

`PersistentStore` 每个事务提交后把全量状态原子快照到 `matchmaking-state.json`。新进程打开同一目录即载入。启动时 `service.recover()`：

1. 把任何防御性残留的 `claiming` 记录重置为 `queued`（原子协议下正常不会出现）；
2. flush 待发通知（此刻通常无通道，行保留，等客户端订阅回放）；
3. 之后的 tick 看到队列已空（删除与建局同事务落盘），且 `hasActiveGameForUser` 索引保证已有 `negotiating` 对局的用户不会被再次配对；
4. 新用户照常配对。

---

## 3. 本地验证（均可直接运行）

```bash
# 1) 自动化套件（零依赖，Node 18+；已在 Node 20.19.5 / 24.19.0 跑通 35/35）
npm test                 # 等价于 node scripts/run-tests.js

# 2) 叙事样例：三大情形 + 重启，92 条断言，全绿时退出码 0
npm run match:demo        # node examples/demo.js

# 3) 真实 HTTP + SSE 回环端到端：16 条断言
npm run match:e2e         # node examples/e2e-sse.js

# 4) 启动可手工点击的验证台（默认 5050 端口）
npm run match:serve       # 浏览器打开 http://localhost:5050
#   DATA_DIR=./.mm-data npm run match:serve   # 落盘，可 kill 后重启验证恢复
#   TICK_INTERVAL_MS=0 npm run match:serve    # 关闭自动配对，用页面/POST /api/tick 手动触发
```

socket.io 参考入口（仓库已声明 `socket.io@2.3.0`，需先 `npm install`）：

```bash
npm install
PORT=5051 npm run match:serve:socketio
# 客户端事件：emit('matchmaking:enqueue',{userId}) / emit('matchmaking:subscribe',{userId,lastEventId})
# 监听：on('matchCompleted', e => …)
```

### 测试与样例如何覆盖题目指定的三种情形

| 题目情形 | 自造样例 / 用例 | 关键断言 |
| --- | --- | --- |
| **重复入队** | `test/enqueue.test.js`「same user + same queue repeated submit returns the SAME record」；`examples/demo.js` 场景一；`examples/e2e-sse.js` `[1]`；`test/e2e-http.test.js`「duplicate enqueue over HTTP」 | 三次提交返回同一 `record.id`；`duplicated` 标志正确；队列/唯一索引各 1 条；存储层 `UNIQUE_VIOLATION`；同用户不同队列各一条；并发 3 个 tick 只产 1 局 |
| **事务中途失败** | `test/transaction-failure.test.js` 对 `claim / insertGame / deleteQueue / insertNotifications / commit` 五个故障点**参数化**注入一次性故障；另有「持续故障」「同轮两对互不阻塞」；`examples/demo.js` 场景二（5×12 断言） | 失败轮 `matched=0` 且错误带 `step`；两条排队记录原 id、`queued` 状态、索引完好；`games=0`、`notifications=0`；订阅方 0 事件；清故障后下一轮同一对成功，**全局仅 1 局**、双方各 1 事件；再 tick 不重复配对 |
| **订阅重连** | `test/subscriptions.test.js`（9 用例）、`test/e2e-http.test.js`（真实 SSE 帧/游标/断链）、`examples/demo.js` 场景三、`examples/e2e-sse.js` `[2]–[6]` | 离线匹配后订阅回放恰好 1 条且 `gameId` 一致；带 `Last-Event-ID` 重连 0 重复；无游标重连回放同一事件 id；多设备各收 1 ；关闭通道后 sink 零写入且 hub 摘除；坏 sink 自动关通道不影响他人；通知管道抛错两次后重试，恢复后每通道恰好 1 次、重复 flush 不重复；HTTP 层销毁 socket 后服务器健康且重连补投 |
| **重启 / 通知中断**（题目附加要求） | `test/restart-recovery.test.js`（真实临时目录 `PersistentStore`，新 service 模拟进程重启）；`test/e2e-http.test.js`「persistent dataDir server reloads state after restart」；`examples/demo.js` 附加演示 | 重启后对局仍为 `negotiating` 且 id 不变、队列 0；`recover()+tick` 不重新配对；alice/bob 重连补投原 gameId 事件；新用户可继续配对；快照为合法 JSON 且无 `.tmp` 残留 |

测试运行结果（本次实现后实测）：

```
node scripts/run-tests.js         → tests 35 / pass 35 / fail 0  (Node v24.19.0)
"D:/soft/nvm/nodejs/node.exe" scripts/run-tests.js → # tests 35 / # pass 35 / # fail 0 (Node v20.19.5)
node examples/demo.js            → 92 项断言通过，0 失败，exit 0
node examples/e2e-sse.js         → 16 项断言通过，0 失败，exit 0
```

> 复现试验故障的方法：在任意脚本里拿到 `service` 后设置 `service.faults = { insertGame: 1 }`（一次性）或 `service.faults = (step) => step === 'deleteQueue'`（持续），再 `await service.tick()` 即可观察回滚与下一轮恢复。

## 4. 与现有 Gomoku 服务的集成

现有 `server.ts` 是房间制实时对局服务（socket.io v2），其 `move/roomChat/joinRoom` 等事件保持不变。匹配子系统以独立模块提供，接入只需约 5 行：

```ts
// server.ts 顶部（或新建 matchmaking 启动文件）
const { MatchmakingService, MemoryStore } = require('./matchmaking');
const { attachMatchmaking } = require('./matchmaking/socketio-adapter');

const matchmaking = new MatchmakingService({ store: new MemoryStore() }); // 生产换成 PersistentStore/DB
attachMatchmaking(io, matchmaking);
setInterval(() => matchmaking.tick().catch(console.error), 500);
```

客户端在进入匹配时 `socket.emit('matchmaking:enqueue', { userId })`、`socket.emit('matchmaking:subscribe', { userId })`，监听 `matchCompleted` 拿到 `{ gameId, status:'negotiating', opponentUserId }` 后，再沿用现有 `joinRoom('room-' + gameId)` / `setPlayingColor` / `move` 流程进入协商与对局（建议把 `gameId` 作为房间号）。HTTP/SSE 验证台与 `examples/e2e-sse.js` 则给出了不依赖 socket.io 的等价协议，便于 CI 与本地排查。

## 5. 设计取舍与生产化备注

- **为什么自带事务存储而不直接上数据库**：任务要求“可本地验证”，零依赖内存/文件事务让故障注入、重启模拟和 CI 都确定性可跑；`Transaction` 的方法集就是数据库事务的映射，替换为 SQL 适配器不改变 service/hub 语义。
- **投递语义**：服务端对“同一订阅 epoch + 游标”做到恰好一次投递（游标去重），跨重连是 at-least-once + 客户端按事件 id 去重；这比盲目保证“全局恰好一次”更适合长连接，且不会丢事件。
- **ID 生成**：默认 `crypto.randomBytes` 随机 id，跨进程/重启不碰撞；测试与 demo 可注入确定性 id 工厂。
- **多实例部署**：当前进程内互斥串行化 tick；多实例时需共享数据库并依赖条件认领 + 唯一索引（或对配对行 `SELECT ... FOR UPDATE SKIP LOCKED`）保证一对只被一个实例收尾；outbox 投递可由各实例争抢领取 pending 行或用 `LISTEN/NOTIFY` 唤醒。
- **未覆盖的边界**：用户在匹配中取消（`POST /api/cancel` / `service.cancel` 已实现并测试了删除路径的基础行为）、对局结束后的状态流转（`games.status` 已预留 `playing`，活跃对局索引会在终态后放行再次匹配）、鉴权与限流——这些属于产品化外围，不影响本次收敛核心。
