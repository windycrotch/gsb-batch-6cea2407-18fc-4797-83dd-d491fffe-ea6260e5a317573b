'use strict';

const { describe, test, afterEach } = require('node:test');
const assert = require('node:assert/strict');
const {
  MatchmakingService,
  PersistentStore,
  SubscriptionHub,
} = require('../matchmaking');
const { makeTempDir, rimraf } = require('./helpers');

const dirs = [];
afterEach(() => {
  for (const dir of dirs.splice(0)) rimraf(dir);
});

/**
 * Restart / notification-interruption recovery with a REAL on-disk store.
 *
 * Process 1: enqueue alice+bob, run a match with no subscribers (so the
 *            completion notifications are durable but undelivered), then
 *            "exit" (drop the service/store references).
 * Process 2: open the same data directory with a brand-new service + hub,
 *            run recover(), and verify:
 *              - the committed game survived and is still `negotiating`,
 *              - the queue is empty (both deletes were committed atomically),
 *              - a fresh tick does NOT re-pair the same users / create a 2nd game,
 *              - resubscribing alice/bob replays the missed events with the
 *                original game id,
 *              - a NEW pair can still be matched in the restarted process.
 */
describe('restart recovery (匹配进程重启 / 通知中断)', () => {
  test('committed match survives restart; no re-pair; missed notifications replay; new pairs still work', async () => {
    const dir = makeTempDir('gomoku-mm-restart-');
    dirs.push(dir);

    const gameId = await runFirstProcess(dir);

    // ---- "restart": new process, same files ----------------------------------
    const store2 = new PersistentStore(dir);
    const hub2 = new SubscriptionHub();
    const logs2 = [];
    const service2 = new MatchmakingService({
      store: store2,
      hub: hub2,
      logger: {
        log() {},
        info() {},
        warn: (...a) => logs2.push(a),
        error() {},
      },
    });

    const loaded = store2.snapshot();
    assert.equal(loaded.games.length, 1, 'game persisted across restart');
    assert.equal(loaded.games[0].id, gameId);
    assert.equal(loaded.games[0].status, 'negotiating');
    assert.equal(
      loaded.queue.length,
      0,
      'queue deletes persisted too (atomic commit)'
    );
    assert.equal(loaded.notifications.length, 2, 'outbox events persisted');

    const recovery = service2.recover();
    assert.equal(recovery.resetClaiming, 0);

    // Matcher wakes up and scans: nothing queued for the old pair.
    const wakeTick = await service2.tick();
    assert.equal(wakeTick.matched.length, 0);
    assert.equal(
      store2.snapshot().games.length,
      1,
      'already-created game is never paired again'
    );

    // Clients reconnect and catch up the notifications that were never pushed.
    const chA = service2.subscribe('alice');
    const chB = service2.subscribe('bob');
    assert.equal(chA.received.length, 1, 'alice catches up exactly one event');
    assert.equal(chB.received.length, 1, 'bob catches up exactly one event');
    assert.equal(chA.received[0].gameId, gameId);
    assert.equal(chB.received[0].gameId, gameId);
    assert.equal(
      chA.received[0].id,
      loaded.notifications.find(n => n.userId === 'alice').id
    );

    // Reconnect again with the event cursor -> no replay duplicates.
    const chA2 = service2.subscribe('alice', {
      lastEventId: chA.received[0].id,
    });
    assert.equal(chA2.received.length, 0);

    // The restarted matcher still serves fresh users.
    service2.enqueue({ userId: 'carol' });
    service2.enqueue({ userId: 'dave' });
    const newRound = await service2.tick();
    assert.equal(newRound.matched.length, 1);
    assert.equal(newRound.matched[0].userA, 'carol');
    assert.equal(
      store2.snapshot().games.length,
      2,
      'new pair creates a new game'
    );

    service2.close();
  });

  test('state file is a valid atomic snapshot after every commit (no torn JSON)', async () => {
    const fs = require('fs');
    const path = require('path');
    const dir = makeTempDir('gomoku-mm-snapshot-');
    dirs.push(dir);

    const store = new PersistentStore(dir);
    const service = new MatchmakingService({ store, logger: silentLogger() });
    service.enqueue({ userId: 'u1' });
    service.enqueue({ userId: 'u2' });
    await service.tick();
    service.enqueue({ userId: 'u3' });
    service.enqueue({ userId: 'u4' });
    await service.tick();

    const file = path.join(dir, 'matchmaking-state.json');
    assert.ok(fs.existsSync(file));
    const parsed = JSON.parse(fs.readFileSync(file, 'utf8')); // would throw if torn
    assert.equal(parsed.games.length, 2);
    assert.equal(parsed.queue.length, 0);

    // No leftover temp files from atomic rename.
    const leftovers = fs
      .readdirSync(dir)
      .filter(f => f.endsWith('.tmp') || f.includes('.tmp-'));
    assert.deepEqual(leftovers, []);
    service.close();
  });

  test('reopening a directory with no state starts empty', () => {
    const dir = makeTempDir('gomoku-mm-fresh-');
    dirs.push(dir);
    const store = new PersistentStore(dir);
    assert.equal(store.snapshot().queue.length, 0);
    assert.equal(store.snapshot().games.length, 0);
  });
});

async function runFirstProcess(dir) {
  const store = new PersistentStore(dir);
  const hub = new SubscriptionHub(); // deliberately NO subscribers
  const service = new MatchmakingService({
    store,
    hub,
    logger: silentLogger(),
  });

  service.enqueue({ userId: 'alice', displayName: 'Alice' });
  service.enqueue({ userId: 'bob', displayName: 'Bob' });
  const round = await service.tick();
  assert.equal(round.matched.length, 1);
  assert.equal(round.matched[0].status, 'negotiating');

  // Simulate process exit: stop timers and drop references. The PersistentStore
  // has no open handles; the snapshot was fsynced + renamed at commit.
  service.close();
  return round.matched[0].gameId;
}

function silentLogger() {
  return { log() {}, info() {}, warn() {}, error() {}, debug() {} };
}
