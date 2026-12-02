'use strict';

/**
 * 网络层端到端样例：启动真实 HTTP + SSE 服务器（回环随机端口），用原生
 * http 客户端走完“重复入队 → 实时推送 → 离线补投 → Last-Event-ID 重连 →
 * 断链安全 → 断线后重连补投”的完整链路。
 *
 *   node examples/e2e-sse.js     或      npm run match:e2e
 *
 * 不依赖任何第三方包；所有断言失败都会以退出码 1 结束。
 */

const http = require('http');
const { createMatchmakingHttpServer } = require('../matchmaking/http-server');

const logger = {
  log() {},
  info() {},
  debug() {},
  warn: (...a) => console.warn('[server:warn]', ...a),
  error: (...a) => console.error('[server:error]', ...a),
};

let assertions = 0;
let failures = 0;
function assert(cond, message) {
  assertions += 1;
  if (cond) {
    console.log(`    ✅ ${message}`);
  } else {
    failures += 1;
    console.log(`    ❌ ${message}`);
  }
}
const sleep = ms => new Promise(r => setTimeout(r, ms));

function request(port, method, urlPath, body) {
  const payload = body ? JSON.stringify(body) : null;
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        host: '127.0.0.1',
        port,
        path: urlPath,
        method,
        headers: payload
          ? {
              'Content-Type': 'application/json',
              'Content-Length': Buffer.byteLength(payload),
            }
          : {},
      },
      res => {
        let raw = '';
        res.setEncoding('utf8');
        res.on('data', c => (raw += c));
        res.on('end', () => {
          let json = null;
          try {
            json = JSON.parse(raw);
          } catch {
            json = raw;
          }
          resolve({ status: res.statusCode, body: json });
        });
      }
    );
    req.on('error', reject);
    if (payload) req.write(payload);
    req.end();
  });
}

/** Minimal SSE client: parses `id/event/data` frames from the stream. */
function openSse(port, userId, { lastEventId } = {}) {
  const params = new URLSearchParams({ userId });
  if (lastEventId) params.set('lastEventId', lastEventId);
  const headers = {};
  if (lastEventId) headers['Last-Event-ID'] = lastEventId;

  const client = {
    events: [],
    connected: false,
    errors: [],
    _waiters: [],
    req: null,
    res: null,
  };

  const req = http.get(
    { host: '127.0.0.1', port, path: `/api/events?${params}`, headers },
    res => {
      client.res = res;
      client.connected = true;
      let buffer = '';
      res.setEncoding('utf8');
      res.on('data', chunk => {
        buffer += chunk;
        let idx;
        while ((idx = buffer.indexOf('\n\n')) !== -1) {
          const frame = buffer.slice(0, idx);
          buffer = buffer.slice(idx + 2);
          const parsed = parseFrame(frame);
          if (parsed && parsed.event === 'matchCompleted') {
            client.events.push(parsed);
            const waiters = client._waiters.splice(0);
            for (const w of waiters) w(parsed);
          }
        }
      });
      res.on('error', e => client.errors.push(e));
    }
  );
  req.on('error', e => client.errors.push(e));
  client.req = req;

  client.waitForEvent = (timeoutMs = 3000, predicate = () => true) =>
    new Promise((resolve, reject) => {
      const hit = client.events.find(predicate);
      if (hit) return resolve(hit);
      const timer = setTimeout(() => {
        client._waiters = client._waiters.filter(w => w !== handler);
        reject(
          new Error(`等待 SSE 事件超时（已收 ${client.events.length} 条）`)
        );
      }, timeoutMs);
      const handler = frame => {
        if (predicate(frame)) {
          clearTimeout(timer);
          resolve(frame);
        }
      };
      client._waiters.push(handler);
    });
  client.close = () => {
    try {
      req.destroy();
    } catch {
      /* noop */
    }
  };
  return client;
}

function parseFrame(raw) {
  let id = null;
  let event = 'message';
  const data = [];
  for (const line of raw.split('\n')) {
    if (line.startsWith('id:')) id = line.slice(3).trim();
    else if (line.startsWith('event:')) event = line.slice(6).trim();
    else if (line.startsWith('data:')) data.push(line.slice(5).trim());
  }
  if (data.length === 0) return null;
  try {
    return { id, event, data: JSON.parse(data.join('\n')) };
  } catch {
    return null;
  }
}

async function waitConnected(client, ms = 2000) {
  const deadline = Date.now() + ms;
  while (!client.connected && Date.now() < deadline) await sleep(10);
  if (!client.connected) throw new Error('SSE 未能建立连接');
  await sleep(80); // 等服务端完成 subscribe + 回放注册
}

async function main() {
  console.log('网络端到端样例：HTTP + SSE（零第三方依赖）');
  const { server, service } = createMatchmakingHttpServer({ logger });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const port = server.address().port;
  console.log(`  服务器已启动: http://127.0.0.1:${port}`);
  const sseClients = [];
  const sse = (...args) => {
    const c = openSse(port, ...args);
    sseClients.push(c);
    return c;
  };

  try {
    const health = await request(port, 'GET', '/api/health');
    assert(
      health.status === 200 && health.body.ok === true,
      'GET /api/health = 200'
    );

    console.log('\n[1] 重复入队走 HTTP：第二次返回同一条记录');
    const e1 = await request(port, 'POST', '/api/enqueue', {
      userId: 'alice',
      displayName: 'Alice',
    });
    const e2 = await request(port, 'POST', '/api/enqueue', { userId: 'alice' });
    assert(
      e1.body.duplicated === false && e2.body.duplicated === true,
      '首次新建、重复标记 duplicated=true'
    );
    assert(e2.body.record.id === e1.body.record.id, '两次入队 record id 相同');

    console.log('\n[2] Alice 先挂 SSE（实时通道），Bob 入队后执行配对');
    const aliceLive = sse('alice');
    await waitConnected(aliceLive);
    await request(port, 'POST', '/api/enqueue', { userId: 'bob' });
    const tick = await request(port, 'POST', '/api/tick', {});
    assert(
      tick.body.matched.length === 1 && tick.body.errors.length === 0,
      '一轮配对产出 1 局、无错误'
    );
    const gameId = tick.body.matched[0].gameId;
    const aliceEventId = tick.body.matched[0].notificationIds[0];
    console.log(
      `    配对结果: ${tick.body.matched[0].userA}+${tick.body.matched[0].userB} -> ${gameId}`
    );

    const aliceFrame = await aliceLive.waitForEvent(
      3000,
      f => f.data.gameId === gameId
    );
    assert(
      aliceFrame.id === aliceEventId,
      'Alice 实时收到的 SSE id 与 outbox 通知 id 一致'
    );
    assert(
      aliceFrame.data.gameId === gameId &&
        aliceFrame.data.status === 'negotiating',
      '事件携带对局标识且状态为 negotiating'
    );
    await sleep(400);
    assert(
      aliceLive.events.length === 1,
      'Alice 实时流恰好 1 条完成事件（无重复）'
    );

    console.log('\n[3] Bob 配对时不在线，事后连接 SSE -> 服务端回放补投');
    const bobLate = sse('bob');
    const bobFrame = await bobLate.waitForEvent(
      3000,
      f => f.data.gameId === gameId
    );
    assert(bobFrame.data.gameId === gameId, 'Bob 重连后补投到同一对局事件');
    assert(bobLate.events.length === 1, 'Bob 只收到补投的 1 条');

    console.log('\n[4] Alice 带 Last-Event-ID 重连 -> 游标之后无事件');
    const aliceReconnect = sse('alice', { lastEventId: aliceFrame.id });
    await waitConnected(aliceReconnect);
    await sleep(700);
    assert(aliceReconnect.events.length === 0, '游标重连不重复推送');

    console.log(
      '\n[5] 订阅者中途断开：通道摘除，后续配对不写已关闭连接，服务保持健康'
    );
    await request(port, 'POST', '/api/enqueue', { userId: 'erin' });
    await request(port, 'POST', '/api/enqueue', { userId: 'frank' });
    const erinStream = sse('erin');
    await waitConnected(erinStream);
    assert(
      service.hub.channelCount('erin') === 1,
      'Erin 在线时 hub 中有 1 个通道'
    );
    erinStream.close();
    await sleep(300);
    assert(service.hub.channelCount('erin') === 0, '断开后通道立即摘除');

    const tick2 = await request(port, 'POST', '/api/tick', {});
    assert(
      tick2.body.matched.length === 1 && tick2.body.matched[0].userA === 'erin',
      'Erin+Frank 仍正常完成配对（与订阅状态无关）'
    );
    const gameId2 = tick2.body.matched[0].gameId;
    const health2 = await request(port, 'GET', '/api/health');
    assert(health2.status === 200, '发生断链写入场景后服务器仍然健康');
    const state = await request(port, 'GET', '/api/state');
    assert(
      state.body.state.gameCount === 2 && state.body.state.queueCount === 0,
      '服务端状态：2 盘对局、队列清空'
    );

    console.log('\n[6] Erin 重新订阅 -> 断线期间漏掉的事件经回放补上');
    const erinBack = sse('erin');
    const erinFrame = await erinBack.waitForEvent(
      3000,
      f => f.data.gameId === gameId2
    );
    assert(erinFrame.data.gameId === gameId2, 'Erin 重连补投到第二局事件');

    console.log(`\n样例结束：${assertions} 项断言，${failures} 项失败。`);
  } catch (error) {
    failures += 1;
    console.error('样例执行异常:', error);
  } finally {
    for (const c of sseClients) {
      try {
        c.close();
      } catch {
        /* noop */
      }
    }
    if (typeof server.closeAllConnections === 'function') {
      try {
        server.closeAllConnections();
      } catch {
        /* noop */
      }
    }
    await new Promise(resolve => server.close(resolve));
    process.exit(failures === 0 ? 0 : 1);
  }
}

main();
