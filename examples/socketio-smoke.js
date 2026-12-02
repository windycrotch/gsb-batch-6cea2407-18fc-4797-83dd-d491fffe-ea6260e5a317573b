'use strict';

/**
 * 真实 socket.io 传输冒烟样例（需要仓库依赖已安装：socket.io 与 socket.io-client）。
 *
 *   node examples/socketio-smoke.js
 *
 * 用真实的 socket.io v2 服务器 + 客户端验证适配层端到端：
 *   两个客户端 connect -> subscribe -> enqueue（含重复入队 ack）->
 *   服务端 tick -> 双方各自收到一帧 matchCompleted（同一 gameId）->
 *   一个客户端断开 -> 后续不向死连接写入。
 *
 * 若环境未安装 socket.io-client（例如只装了根依赖而未装 client/），脚本
 * 打印跳过说明并以 0 退出；适配层逻辑已由 test/socketio-adapter.test.js
 * 用 fake socket 覆盖，HTTP/SSE 链路由 npm run match:e2e 覆盖。
 */

const http = require('http');
const { MatchmakingService, MemoryStore } = require('../matchmaking');
const { attachMatchmaking } = require('../matchmaking/socketio-adapter');

let socketIo;
let ioClient;
try {
  socketIo = require('socket.io');
  // eslint-disable-next-line global-require
  ioClient = require('socket.io-client');
} catch (error) {
  console.log(
    '[socketio-smoke] 跳过：缺少 socket.io / socket.io-client（%s）。',
    error.message
  );
  console.log(
    '  可运行 `npm install` 后重试；核心验证请用 `npm test` 与 `npm run match:e2e`。'
  );
  process.exit(0);
}

const sleep = ms => new Promise(r => setTimeout(r, ms));

async function emitAck(socket, event, payload) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(
      () => reject(new Error(`ack timeout: ${event}`)),
      3000
    );
    socket.emit(event, payload, ack => {
      clearTimeout(timer);
      resolve(ack);
    });
  });
}

function waitForEvent(
  socket,
  eventName,
  timeoutMs = 3000,
  predicate = () => true
) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(
      () => reject(new Error(`waiting ${eventName} timeout`)),
      timeoutMs
    );
    socket.on(eventName, function handler(payload) {
      if (!predicate(payload)) return;
      clearTimeout(timer);
      socket.off(eventName, handler);
      resolve(payload);
    });
  });
}

async function main() {
  let assertions = 0;
  let failures = 0;
  const check = (cond, msg) => {
    assertions += 1;
    console.log(`  ${cond ? '✅' : '❌'} ${msg}`);
    if (!cond) failures += 1;
  };

  const service = new MatchmakingService({
    store: new MemoryStore(),
    logger: { log() {}, info() {}, warn() {}, error() {}, debug() {} },
  });
  const httpServer = http.createServer((req, res) => {
    res.writeHead(200);
    res.end('ok');
  });
  const io = socketIo(httpServer, { serveClient: false });
  attachMatchmaking(io, service);

  await new Promise(resolve => httpServer.listen(0, '127.0.0.1', resolve));
  const port = httpServer.address().port;
  const url = `http://127.0.0.1:${port}`;
  console.log(`socket.io smoke server on ${url}`);

  const alice = ioClient(url, { transports: ['polling'], forceNew: true });
  const bob = ioClient(url, { transports: ['polling'], forceNew: true });
  await Promise.all([
    new Promise((res, rej) => {
      alice.on('connect', res);
      alice.on('connect_error', rej);
    }),
    new Promise((res, rej) => {
      bob.on('connect', res);
      bob.on('connect_error', rej);
    }),
  ]);
  console.log('两个 socket.io 客户端已连接');

  const aliceEventPromise = waitForEvent(alice, 'matchCompleted');
  const bobEventPromise = waitForEvent(bob, 'matchCompleted');

  const subA = await emitAck(alice, 'matchmaking:subscribe', {
    userId: 'alice',
  });
  const subB = await emitAck(bob, 'matchmaking:subscribe', { userId: 'bob' });
  check(subA.ok && subB.ok, '双方 subscribe ack 成功');

  const enqA1 = await emitAck(alice, 'matchmaking:enqueue', {
    userId: 'alice',
  });
  const enqA2 = await emitAck(alice, 'matchmaking:enqueue', {
    userId: 'alice',
  });
  const enqB = await emitAck(bob, 'matchmaking:enqueue', { userId: 'bob' });
  check(enqA1.ok && enqA1.duplicated === false, 'Alice 首次入队');
  check(
    enqA2.duplicated === true && enqA2.record.id === enqA1.record.id,
    'Alice 重复入队返回同一条记录（ack）'
  );
  check(enqB.ok === true, 'Bob 入队');

  const round = await service.tick();
  check(round.matched.length === 1, '服务端 tick 完成 1 对配对');
  const gameId = round.matched[0].gameId;

  const [evtA, evtB] = await Promise.all([aliceEventPromise, bobEventPromise]);
  check(
    evtA.gameId === gameId && evtA.type === 'matchCompleted',
    'Alice 经真实 socket.io 收到 matchCompleted 且 gameId 正确'
  );
  check(evtB.gameId === gameId, 'Bob 经真实 socket.io 收到同一 gameId 的事件');
  check(
    evtA.id === round.matched[0].notificationIds[0],
    '事件 id 与 outbox 通知 id 一致'
  );

  // Disconnect Alice; her channel must close and no further frame reaches her.
  alice.disconnect();
  await sleep(300);
  check(
    service.hub.channelCount('alice') === 0,
    '客户端断开后适配层关闭通道并摘除'
  );

  // A new pair involving a fresh user and Bob? Bob already has an active game
  // guard; use carol+dave with a fresh socket for carol to prove the server
  // keeps pushing after the earlier disconnect.
  const carol = ioClient(url, { transports: ['polling'], forceNew: true });
  await new Promise((res, rej) => {
    carol.on('connect', res);
    carol.on('connect_error', rej);
  });
  const carolEvent = waitForEvent(carol, 'matchCompleted');
  await emitAck(carol, 'matchmaking:subscribe', { userId: 'carol' });
  service.enqueue({ userId: 'carol' });
  service.enqueue({ userId: 'dave' });
  const round2 = await service.tick();
  const evtC = await carolEvent;
  check(
    round2.matched.length === 1 && evtC.gameId === round2.matched[0].gameId,
    '断开场景后新客户端仍经 socket.io 正常收到事件'
  );

  console.log(`\nsocket.io smoke: ${assertions} 项断言，${failures} 项失败。`);
  carol.disconnect();
  bob.disconnect();
  io.close();
  await new Promise(resolve => httpServer.close(resolve));
  process.exit(failures === 0 ? 0 : 1);
}

main().catch(error => {
  console.error('socketio-smoke 异常:', error);
  process.exit(1);
});
