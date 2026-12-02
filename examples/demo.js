'use strict';

/**
 * 自造样例演示（无需任何外部依赖 / 数据库 / 网络）：
 *
 *   node examples/demo.js        或      npm run match:demo
 *
 * 用一个确定性的内存事务库 + 可注入故障的 MatchmakingService，现场重演题目
 * 要求覆盖的三种情形，并对每条不变量做断言；任何一条不满足都会以非零码退出。
 *
 *   场景一  重复入队：同一用户同一队列重复提交 -> 始终返回同一条记录
 *   场景二  事务中途失败：在建局 / 删排队记录等步骤注入故障 -> 无孤立对局、
 *           无半删记录，下一轮同一对用户重新配上且只产生一盘
 *   场景三  订阅重连：离线期间的完成事件在重新订阅时补投；带 Last-Event-ID
 *           重连不重复；断开的通道不再被写入；通知管道失败后重试恰好一次
 *
 * 另外附一段“进程重启”演示：用 PersistentStore 落盘，新建 service 模拟重启。
 */

const fs = require('fs');
const os = require('os');
const path = require('path');
const {
  MatchmakingService,
  MemoryStore,
  PersistentStore,
  SubscriptionHub,
  InjectedFailure,
} = require('../matchmaking');

let passed = 0;
let failed = 0;
const checks = [];

function check(name, cond, detail) {
  if (cond) {
    passed += 1;
    checks.push({ name, ok: true });
    console.log(`    ✅ ${name}`);
  } else {
    failed += 1;
    checks.push({ name, ok: false, detail });
    console.log(`    ❌ ${name}${detail ? `  -- ${detail}` : ''}`);
  }
}

function makeService({ persistentDir, seqStart = 0 } = {}) {
  let seq = seqStart;
  let now = 1_700_000_000_000;
  const store = persistentDir
    ? new PersistentStore(persistentDir)
    : new MemoryStore();
  const hub = new SubscriptionHub();
  const logger = { log() {}, info() {}, warn() {}, error() {}, debug() {} };
  const service = new MatchmakingService({
    store,
    hub,
    logger,
    clock: () => now,
    ids: {
      queue: () => `q_${String(++seq).padStart(4, '0')}`,
      game: () => `game_${String(++seq).padStart(4, '0')}`,
      notification: () => `evt_${String(++seq).padStart(4, '0')}`,
      attempt: () => `att_${String(++seq).padStart(4, '0')}`,
    },
  });
  return {
    service,
    store,
    hub,
    advance(ms) {
      now += ms;
    },
  };
}

function banner(title) {
  console.log('\n' + '═'.repeat(72));
  console.log(title);
  console.log('═'.repeat(72));
}

function scenarioDuplicateEnqueue() {
  banner('场景一 · 重复入队：同一用户在同一队列最多一条有效记录');
  const { service, store } = makeService();

  const r1 = service.enqueue({ userId: 'alice', displayName: '爱丽丝' });
  const r2 = service.enqueue({
    userId: 'alice',
    displayName: '爱丽丝（重复提交）',
  });
  const r3 = service.enqueue({ userId: 'alice' });

  console.log(
    `  第 1 次入队: duplicated=${r1.duplicated} record=${r1.record.id}`
  );
  console.log(
    `  第 2 次入队: duplicated=${r2.duplicated} record=${r2.record.id}`
  );
  console.log(
    `  第 3 次入队: duplicated=${r3.duplicated} record=${r3.record.id}`
  );

  check(
    '首次入队是新记录',
    r1.duplicated === false && r1.record.id === 'q_0001'
  );
  check(
    '重复提交返回同一条记录 id',
    r2.record.id === r1.record.id && r3.record.id === r1.record.id
  );
  check('重复提交不覆盖原记录内容', r2.record.displayName === '爱丽丝');
  check('队列中有效记录恰好 1 条', store.snapshot().queue.length === 1);
  check('唯一活跃键索引恰好 1 条', store.snapshot().activeKeys.length === 1);

  // 并发/竞争语义：唯一约束在存储层兜底（这里直接验证约束行为）。
  let constraintThrew = false;
  try {
    store.runInTransaction(tx => {
      tx.insertQueueEntry({
        id: 'q_evil',
        queueId: 'default',
        userId: 'alice',
        status: 'queued',
        createdAt: 1,
      });
    });
  } catch (error) {
    constraintThrew = error.code === 'UNIQUE_VIOLATION';
  }
  check('存储层唯一约束拒绝第二条活跃记录', constraintThrew);
  service.close();
}

async function scenarioMidTransactionFailure() {
  banner('场景二 · 事务中途失败：回滚干净，下一轮重新配对同一对');
  const steps = [
    'claim',
    'insertGame',
    'deleteQueue',
    'insertNotifications',
    'commit',
  ];

  for (const step of steps) {
    console.log(`\n  ── 注入故障点: ${step}（一次性）──`);
    const { service, store } = makeService();
    const chA = service.subscribe('alice');
    const chB = service.subscribe('bob');
    const enqA = service.enqueue({ userId: 'alice' }).record;
    const enqB = service.enqueue({ userId: 'bob' }).record;

    service.faults = { [step]: 1 };
    const failed = await service.tick();

    check(`[${step}] 失败轮次没有产生对局结果`, failed.matched.length === 0);
    check(
      `[${step}] 错误被捕获并标记故障步骤`,
      failed.errors.length === 1 && failed.errors[0].step === step
    );

    const snap = store.snapshot();
    check(`[${step}] 两条排队记录都还在`, snap.queue.length === 2);
    check(
      `[${step}] 记录仍是原始 id 且状态 queued`,
      snap.queue.find(q => q.userId === 'alice')?.id === enqA.id &&
        snap.queue.find(q => q.userId === 'bob')?.id === enqB.id &&
        snap.queue.every(q => q.status === 'queued')
    );
    check(`[${step}] 没有孤立对局`, snap.games.length === 0);
    check(`[${step}] 没有半写通知`, snap.notifications.length === 0);
    check(
      `[${step}] 订阅方未收到任何事件`,
      chA.received.length === 0 && chB.received.length === 0
    );

    // 故障解除，下一轮收敛。
    service.faults = null;
    const retry = await service.tick();
    const match = retry.matched[0];
    check(
      `[${step}] 下一轮成功配对同一对`,
      retry.errors.length === 0 &&
        match &&
        match.userA === 'alice' &&
        match.userB === 'bob'
    );
    check(
      `[${step}] 成功后两条记录同时消失`,
      store.snapshot().queue.length === 0
    );
    check(`[${step}] 全局只产生一盘对局`, store.snapshot().games.length === 1);
    check(
      `[${step}] 双方各收到恰好一次带 gameId 的事件`,
      chA.received.length === 1 &&
        chB.received.length === 1 &&
        chA.received[0].gameId === match.gameId &&
        chB.received[0].gameId === match.gameId
    );

    const again = await service.tick();
    check(
      `[${step}] 再跑一轮不会重复配对`,
      again.matched.length === 0 && store.snapshot().games.length === 1
    );
    service.close();
  }

  // 独立对不被同一轮中失败的对阻塞。
  console.log('\n  ── 同轮两对：第一对在 deleteQueue 失败，第二对照常提交 ──');
  const { service, store } = makeService();
  service.enqueue({ userId: 'alice' });
  service.enqueue({ userId: 'bob' });
  service.enqueue({ userId: 'carol' });
  service.enqueue({ userId: 'dave' });
  service.faults = { deleteQueue: 1 };
  const round = await service.tick();
  check(
    '失败对记录错误',
    round.errors.length === 1 && round.errors[0].userA === 'alice'
  );
  check(
    '独立第二对成功建局',
    round.matched.length === 1 && round.matched[0].userA === 'carol'
  );
  check(
    '失败对仍在队列等待',
    store
      .snapshot()
      .queue.map(q => q.userId)
      .sort()
      .join(',') === 'alice,bob'
  );
  const retry = await service.tick();
  check(
    '下一轮失败对补上，共两盘对局',
    retry.matched.length === 1 && store.snapshot().games.length === 2
  );
  service.close();
}

async function scenarioSubscriptionReconnect() {
  banner('场景三 · 订阅重连：补投、游标去重、断开不写、失败重试');

  // 3a. 匹配时无订阅 -> 事件 durable；事后订阅补投；游标重连不重复。
  console.log('\n  ── 3a. 通知中断后重新订阅，补上漏掉的完成事件 ──');
  const { service } = makeService();
  service.enqueue({ userId: 'carol' });
  service.enqueue({ userId: 'dave' });
  const round = await service.tick();
  const gameId = round.matched[0].gameId;
  const carolEventId = round.matched[0].notificationIds[0];
  check(
    '匹配时无通道，通知留在 outbox',
    service.snapshot().pendingNotificationCount === 2
  );

  const ch1 = service.subscribe('carol');
  check('事后订阅回放恰好 1 条', ch1.received.length === 1);
  check(
    '补投事件带正确对局标识',
    ch1.received[0].id === carolEventId && ch1.received[0].gameId === gameId
  );

  ch1.close('模拟断线');
  const ch2 = service.subscribe('carol', { lastEventId: carolEventId });
  check('带 Last-Event-ID 重连：无重复补投', ch2.received.length === 0);

  const ch3 = service.subscribe('carol'); // 客户端丢了游标，全量回放
  check(
    '无游标重连：回放同一条 durable 事件（id 不变，客户端按 id 去重）',
    ch3.received.length === 1 && ch3.received[0].id === carolEventId
  );
  check(
    '持久日志中 carol 始终只有 1 条通知',
    service.store.listNotificationsForUser('carol', {}).length === 1
  );
  service.close();

  // 3b. 断开的通道不再被写入。
  console.log('\n  ── 3b. 订阅方断开后不再向已关闭通道写入 ──');
  const hub = new SubscriptionHub();
  let writesAfterClose = 0;
  const channel = hub.subscribe('erin', {
    send: note => {
      if (channel.closed) writesAfterClose += 1;
      return true;
    },
  });
  const note = {
    id: 'evt_x1',
    userSeq: 1,
    userId: 'erin',
    type: 'matchCompleted',
    gameId: 'game_x',
  };
  hub.publish(note);
  hub.unsubscribe(channel);
  hub.publish({ ...note, id: 'evt_x2', userSeq: 2 });
  check('关闭前正常收到 1 条', channel.received.length === 1);
  check('关闭后 hub 已摘除通道', hub.totalChannels() === 0);
  check('关闭后 sink 零写入、无异常', writesAfterClose === 0);

  // sink 抛错/返回 false 也会自动关闭通道，不影响其他订阅者。
  const hub2 = new SubscriptionHub();
  const bad = hub2.subscribe('frank', { send: () => false });
  const good = hub2.subscribe('frank', { send: () => true });
  const frankNote = { ...note, userId: 'frank' };
  const stats = hub2.publish(frankNote);
  check(
    '坏通道被标记 failed 并关闭，好通道仍送达',
    stats.failed === 1 && stats.delivered === 1 && bad.closed && !good.closed
  );
  check('坏通道已从 hub 摘除', hub2.channelCount('frank') === 1);

  // 3c. 通知管道短暂故障 -> outbox 重试 -> 恢复后每通道恰好一次。
  console.log('\n  ── 3c. 通知管道中断两次后恢复，重试投递且不重复 ──');
  const { service: svc2 } = makeService();
  const chA = svc2.subscribe('alice');
  const chB = svc2.subscribe('bob');
  svc2.enqueue({ userId: 'alice' });
  svc2.enqueue({ userId: 'bob' });
  let attempts = 0;
  const realPublisher = svc2.dispatcher.publisher;
  svc2.dispatcher.publisher = n => {
    attempts += 1;
    if (attempts <= 2) throw new InjectedFailure('notify-pipeline');
    return realPublisher(n);
  };
  const r2 = await svc2.tick();
  check('匹配事务已提交（对局存在）', r2.matched.length === 1);
  check(
    '管道故障期间订阅方收不到事件',
    chA.received.length === 0 && chB.received.length === 0
  );
  check(
    '失败通知保留为 pending 并记录尝试',
    svc2.store.listPendingNotifications().length === 2
  );

  svc2.dispatcher.publisher = realPublisher;
  const summary = svc2.flushNotifications();
  check('恢复后重试 flush 投递 2 条', summary.sent === 2);
  check(
    '双方各收到恰好一次',
    chA.received.length === 1 && chB.received.length === 1
  );
  svc2.flushNotifications();
  check(
    '再次 flush 由游标去重，不产生重复',
    chA.received.length === 1 && chB.received.length === 1
  );
  svc2.close();
}

async function scenarioRestart() {
  banner('附加演示 · 匹配进程重启：落盘状态恢复，已建对局不被再次配对');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'gomoku-mm-demo-restart-'));
  try {
    // 进程 1：建盘但没有任何订阅者（通知未投递）。
    const first = makeService({ persistentDir: dir });
    first.service.enqueue({ userId: 'alice' });
    first.service.enqueue({ userId: 'bob' });
    const r1 = await first.service.tick();
    const gameId = r1.matched[0].gameId;
    first.service.close();
    console.log(
      `  进程1: 配对成功 game=${gameId}，状态已原子写入 ${path.join(
        dir,
        'matchmaking-state.json'
      )}`
    );

    // 进程 2：同一目录全新启动（id 序列错开，模拟真实随机 ID 不会碰撞）。
    const second = makeService({ persistentDir: dir, seqStart: 1000 });
    const loaded = second.store.snapshot();
    check(
      '重启后对局仍在且为 negotiating',
      loaded.games.length === 1 &&
        loaded.games[0].id === gameId &&
        loaded.games[0].status === 'negotiating'
    );
    check('重启后排队记录为空（删除已随事务落盘）', loaded.queue.length === 0);

    second.service.recover();
    const wake = await second.service.tick();
    check(
      '重启后的第一轮不会重新配对这对用户',
      wake.matched.length === 0 && second.store.snapshot().games.length === 1
    );

    const chA = second.service.subscribe('alice');
    const chB = second.service.subscribe('bob');
    check(
      '重连订阅补投两条漏掉的完成事件（同一 gameId）',
      chA.received.length === 1 &&
        chB.received.length === 1 &&
        chA.received[0].gameId === gameId &&
        chB.received[0].gameId === gameId
    );

    second.service.enqueue({ userId: 'carol' });
    second.service.enqueue({ userId: 'dave' });
    const fresh = await second.service.tick();
    check(
      '重启后新用户仍可正常匹配',
      fresh.matched.length === 1 && second.store.snapshot().games.length === 2
    );
    second.service.close();
  } finally {
    try {
      fs.rmSync(dir, { recursive: true, force: true });
    } catch {
      /* Windows 清理尽力而为 */
    }
  }
}

async function main() {
  console.log('围棋匹配「入队 → 配对 → 协商对局 → 完成通知」可靠收敛演示');
  console.log(
    '实现：matchmaking/（零运行时依赖）；正式自动化测试：npm test（35 项）'
  );

  scenarioDuplicateEnqueue();
  await scenarioMidTransactionFailure();
  await scenarioSubscriptionReconnect();
  await scenarioRestart();

  banner(`结果：${passed} 项断言通过，${failed} 项失败`);
  if (failed > 0) {
    console.error('演示未通过：存在不变量被破坏。');
    process.exit(1);
  }
  console.log(
    '✅ 三种要求情形（重复入队 / 事务中途失败 / 订阅重连）及重启恢复全部验证通过。'
  );
  console.log('   网络层端到端样例：npm run match:e2e（真实 HTTP + SSE 回环）');
  process.exit(0);
}

main().catch(error => {
  console.error('演示脚本自身异常:', error);
  process.exit(1);
});
