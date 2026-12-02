'use strict';

const { describe, test, after, afterEach } = require('node:test');
const assert = require('node:assert/strict');
const { createMatchmakingHttpServer } = require('../matchmaking/http-server');
const { openSse, postJSON, getJSON, sleep } = require('./helpers');

const silentLogger = { log() {}, info() {}, warn() {}, error() {}, debug() {} };

async function startServer() {
  const { server, service } = createMatchmakingHttpServer({
    logger: silentLogger,
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const port = server.address().port;
  return { server, service, port };
}

describe('end-to-end HTTP + SSE over loopback', () => {
  const ctx = { server: null, service: null, port: 0 };
  const sseClients = [];

  // Track every SSE client so a failed assertion can never leave a stream
  // open and pin the server's close() callback.
  function trackedSse(port, userId, opts) {
    const client = openSse(port, userId, opts);
    sseClients.push(client);
    return client;
  }

  afterEach(() => {
    while (sseClients.length) {
      const client = sseClients.pop();
      try {
        client.close();
      } catch {
        /* noop */
      }
    }
  });

  test('boots and serves health/state', async () => {
    const started = await startServer();
    Object.assign(ctx, started);

    const health = await getJSON(ctx.port, '/api/health');
    assert.equal(health.status, 200);
    assert.equal(health.body.ok, true);

    const state = await getJSON(ctx.port, '/api/state');
    assert.equal(state.status, 200);
    assert.equal(state.body.state.gameCount, 0);

    const missingUser = await getJSON(ctx.port, '/api/events');
    assert.equal(missingUser.status, 400);

    const notFound = await getJSON(ctx.port, '/api/nope');
    assert.equal(notFound.status, 404);
  });

  test('duplicate enqueue over HTTP returns the same record', async () => {
    const r1 = await postJSON(ctx.port, '/api/enqueue', {
      userId: 'alice',
      displayName: 'Alice',
    });
    const r2 = await postJSON(ctx.port, '/api/enqueue', { userId: 'alice' });
    assert.equal(r1.status, 200);
    assert.equal(r1.body.duplicated, false);
    assert.equal(r2.body.duplicated, true);
    assert.equal(r2.body.record.id, r1.body.record.id);
  });

  test('live SSE gets exactly one event; offline user replays on connect; cursor reconnect has no dup', async () => {
    // Alice is subscribed BEFORE the match (live path).
    const aliceSse = trackedSse(ctx.port, 'alice');
    await waitForSocket(aliceSse);

    const bobEnq = await postJSON(ctx.port, '/api/enqueue', { userId: 'bob' });
    assert.equal(bobEnq.status, 200);

    const tick = await postJSON(ctx.port, '/api/tick', {});
    assert.equal(tick.status, 200);
    assert.equal(tick.body.matched.length, 1);
    const gameId = tick.body.matched[0].gameId;

    const aliceFrame = await aliceSse.waitForEvent(
      3000,
      f => f.data.gameId === gameId
    );
    assert.equal(aliceFrame.event, 'matchCompleted');
    assert.equal(aliceFrame.data.userId, undefined); // userId lives only on the row, payload has game fields
    assert.equal(aliceFrame.data.gameId, gameId);
    assert.equal(
      aliceFrame.id,
      tick.body.matched[0].notificationIds[0] || aliceFrame.id
    );
    assert.equal(
      aliceSse.events.length,
      1,
      'alice live stream has exactly one match event'
    );

    // Bob had no subscription during the match -> connects afterwards and gets replay.
    const bobSse = trackedSse(ctx.port, 'bob');
    const bobFrame = await bobSse.waitForEvent(
      3000,
      f => f.data.gameId === gameId
    );
    assert.equal(bobFrame.data.gameId, gameId);
    assert.equal(bobSse.events.length, 1);

    // Alice reconnects with Last-Event-ID -> backlog after cursor is empty.
    const aliceReconnect = trackedSse(ctx.port, 'alice', {
      lastEventId: aliceFrame.id,
    });
    await waitForSocket(aliceReconnect);
    await sleep(500);
    assert.equal(
      aliceReconnect.events.length,
      0,
      'cursor reconnect replays nothing'
    );
    aliceReconnect.close();
    bobSse.close();
    aliceSse.close();
  });

  test('destroying a subscriber socket is safe; later matches do not write to the closed channel', async () => {
    await postJSON(ctx.port, '/api/enqueue', { userId: 'erin' });
    await postJSON(ctx.port, '/api/enqueue', { userId: 'frank' });

    const erinSse = trackedSse(ctx.port, 'erin');
    await waitForSocket(erinSse);
    assert.equal(ctx.service.hub.channelCount('erin'), 1);

    // Client abruptly disconnects.
    erinSse.close();
    await sleep(300);
    assert.equal(
      ctx.service.hub.channelCount('erin'),
      0,
      'channel detached after disconnect'
    );

    // Pair them anyway: the server must survive and must not attempt writes to
    // the closed SSE channel. Frank is offline too -> event stays durable.
    const tick = await postJSON(ctx.port, '/api/tick', {});
    assert.equal(tick.status, 200);
    assert.equal(tick.body.matched.length, 1);
    assert.equal(tick.body.matched[0].userA, 'erin');

    // Server still healthy and responsive.
    const health = await getJSON(ctx.port, '/api/health');
    assert.equal(health.status, 200);

    const state = await getJSON(ctx.port, '/api/state');
    assert.equal(state.body.state.gameCount, 2); // alice+bob and erin+frank
    assert.equal(state.body.state.queueCount, 0);

    // Erin reconnects after the fact and receives the missed event via replay.
    const erinAgain = trackedSse(ctx.port, 'erin');
    const frame = await erinAgain.waitForEvent(3000);
    assert.equal(frame.data.gameId, tick.body.matched[0].gameId);
    erinAgain.close();
  });

  test('persistent dataDir server reloads state after restart (HTTP level)', async () => {
    const { mkdtempSync, rmSync } = require('fs');
    const { tmpdir } = require('os');
    const { join } = require('path');
    const { startMatchmakingServer } = require('../matchmaking/http-server');
    const dir = mkdtempSync(join(tmpdir(), 'gomoku-mm-http-'));
    let first = null;
    let second = null;
    try {
      first = startMatchmakingServer({
        port: 0,
        host: '127.0.0.1',
        dataDir: dir,
        tickIntervalMs: 0,
        logger: silentLogger,
      });
      // startMatchmakingServer listens asynchronously; wait for the port.
      const port1 = await waitForListening(first.server);
      await postJSON(port1, '/api/enqueue', { userId: 'persist-a' });
      await postJSON(port1, '/api/enqueue', { userId: 'persist-b' });
      const tick1 = await postJSON(port1, '/api/tick', {});
      assert.equal(tick1.body.matched.length, 1);
      const gameId = tick1.body.matched[0].gameId;
      first.service.close();
      await closeServer(first.server);

      // Restart against the same directory.
      second = startMatchmakingServer({
        port: 0,
        host: '127.0.0.1',
        dataDir: dir,
        tickIntervalMs: 0,
        logger: silentLogger,
      });
      const port2 = await waitForListening(second.server);
      const state = await getJSON(port2, '/api/state');
      assert.equal(state.body.state.gameCount, 1);
      assert.equal(state.body.state.games[0].id, gameId);
      assert.equal(state.body.state.queueCount, 0);

      const tick2 = await postJSON(port2, '/api/tick', {});
      assert.equal(
        tick2.body.matched.length,
        0,
        'restarted server does not re-pair'
      );

      const sse = trackedSse(port2, 'persist-a');
      const frame = await sse.waitForEvent(3000, f => f.data.gameId === gameId);
      assert.equal(frame.data.gameId, gameId);
    } finally {
      if (sseClients.length) {
        const client = sseClients.pop();
        try {
          client.close();
        } catch {
          /* noop */
        }
      }
      if (second) {
        second.service.close();
        await closeServer(second.server);
      }
      if (first) {
        first.service.close();
        await closeServer(first.server);
      }
      try {
        rmSync(dir, { recursive: true, force: true });
      } catch {
        /* Windows cleanup best-effort */
      }
    }
  });

  after(async () => {
    while (sseClients.length) {
      const client = sseClients.pop();
      try {
        client.close();
      } catch {
        /* noop */
      }
    }
    if (ctx.server) {
      await closeServer(ctx.server);
    }
  });
});

async function waitForSocket(sse, timeoutMs = 2000) {
  const deadline = Date.now() + timeoutMs;
  while (!sse.res && Date.now() < deadline) {
    await sleep(10);
  }
  if (!sse.res) throw new Error('SSE socket did not connect');
  // Give the server a tick to register the channel.
  await sleep(50);
}

function waitForListening(server, timeoutMs = 3000) {
  return new Promise((resolve, reject) => {
    if (server.listening) return resolve(server.address().port);
    const timer = setTimeout(
      () => reject(new Error('server did not start listening')),
      timeoutMs
    );
    server.once('listening', () => {
      clearTimeout(timer);
      resolve(server.address().port);
    });
    server.once('error', error => {
      clearTimeout(timer);
      reject(error);
    });
  });
}

/** Close a server even if long-lived SSE connections are still open. */
function closeServer(server) {
  return new Promise(resolve => {
    const timer = setTimeout(resolve, 2500);
    server.close(() => {
      clearTimeout(timer);
      resolve();
    });
    if (typeof server.closeAllConnections === 'function') {
      try {
        server.closeAllConnections();
      } catch {
        /* noop */
      }
    }
  });
}
