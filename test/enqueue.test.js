'use strict';

const { describe, test, afterEach } = require('node:test');
const assert = require('node:assert/strict');
const { createHarness } = require('./helpers');
const { UniqueViolation, activeQueueKey } = require('../matchmaking');

const harnesses = [];
function h() {
  const harness = createHarness();
  harnesses.push(harness);
  return harness;
}
afterEach(() => {
  for (const harness of harnesses.splice(0)) harness.cleanup();
});

describe('scenario 1 — idempotent enqueue (重复入队)', () => {
  test('same user + same queue repeated submit returns the SAME record', () => {
    const { service, store } = h();

    const first = service.enqueue({ userId: 'alice', displayName: 'Alice' });
    const second = service.enqueue({
      userId: 'alice',
      displayName: 'Alice again',
    });
    const third = service.enqueue({ userId: 'alice' });

    assert.equal(first.duplicated, false);
    assert.equal(second.duplicated, true);
    assert.equal(third.duplicated, true);
    assert.equal(
      second.record.id,
      first.record.id,
      'must return the same queue record id'
    );
    assert.equal(third.record.id, first.record.id);
    assert.equal(
      second.record.createdAt,
      first.record.createdAt,
      'original record untouched'
    );
    assert.equal(
      second.record.displayName,
      'Alice',
      'duplicate must not overwrite the record'
    );

    const snap = store.snapshot();
    assert.equal(snap.queue.length, 1, 'exactly one valid queue record');
    assert.equal(snap.activeKeys.length, 1);
    assert.equal(snap.activeKeys[0].key, activeQueueKey('default', 'alice'));
  });

  test('unique active-key index rejects a second active row at the store boundary', () => {
    const { store } = h();
    store.runInTransaction(tx => {
      tx.insertQueueEntry({
        id: 'q1',
        queueId: 'default',
        userId: 'bob',
        status: 'queued',
        createdAt: 1,
      });
      assert.throws(
        () =>
          tx.insertQueueEntry({
            id: 'q2',
            queueId: 'default',
            userId: 'bob',
            status: 'queued',
            createdAt: 2,
          }),
        UniqueViolation
      );
      // The duplicate check throws BEFORE any q2 mutation; q1 is a valid row
      // of this transaction and commits when the callback returns normally.
    });
    assert.equal(store.snapshot().queue.length, 1);
    assert.equal(store.snapshot().queue[0].id, 'q1');

    // A throwing transaction rolls back even its earlier successful writes.
    assert.throws(
      () =>
        store.runInTransaction(tx => {
          tx.insertQueueEntry({
            id: 'q3',
            queueId: 'default',
            userId: 'carol',
            status: 'queued',
            createdAt: 3,
          });
          throw new Error('boom after write');
        }),
      /boom after write/
    );
    assert.equal(
      store.snapshot().queue.filter(q => q.userId === 'carol').length,
      0
    );
  });

  test('same user in DIFFERENT queues keeps one record per queue', () => {
    const { service, store } = h();
    service.enqueue({ userId: 'alice', queueId: 'ranked' });
    service.enqueue({ userId: 'alice', queueId: 'casual' });
    service.enqueue({ userId: 'alice', queueId: 'ranked' }); // duplicate in ranked

    const snap = store.snapshot();
    assert.equal(snap.queue.length, 2);
    assert.equal(
      service.enqueue({ userId: 'alice', queueId: 'ranked' }).duplicated,
      true
    );
    assert.equal(
      service.enqueue({ userId: 'alice', queueId: 'casual' }).duplicated,
      true
    );
  });

  test('invalid userId is rejected', () => {
    const { service } = h();
    assert.throws(
      () => service.enqueue({ userId: '   ' }),
      /non-empty string userId/
    );
    assert.throws(() => service.enqueue({}), /non-empty string userId/);
  });

  test('happy path: one match removes both records, creates one negotiating game, each user gets exactly one event', async () => {
    const { service, store } = h();
    const chA = service.subscribe('alice');
    const chB = service.subscribe('bob');

    const a = service.enqueue({ userId: 'alice' });
    const b = service.enqueue({ userId: 'bob' });
    assert.equal(a.duplicated, false);
    assert.equal(b.duplicated, false);

    const result = await service.tick();
    assert.equal(result.scanned, 2);
    assert.equal(result.matched.length, 1);
    assert.equal(result.errors.length, 0);

    const match = result.matched[0];
    assert.equal(match.userA, 'alice');
    assert.equal(match.userB, 'bob');
    assert.equal(match.status, 'negotiating');
    assert.match(match.gameId, /^game_/);

    // Both queue records vanished in the same atomic transaction.
    const snap = store.snapshot();
    assert.equal(
      snap.queue.length,
      0,
      'both queue records gone simultaneously'
    );
    assert.equal(snap.activeKeys.length, 0);

    // Exactly one game, in negotiation state, carrying the pair.
    assert.equal(snap.games.length, 1);
    assert.equal(snap.games[0].id, match.gameId);
    assert.equal(snap.games[0].status, 'negotiating');
    assert.deepEqual([snap.games[0].userA, snap.games[0].userB].sort(), [
      'alice',
      'bob',
    ]);

    // Two durable notifications, one per user, both referencing the game.
    assert.equal(snap.notifications.length, 2);
    for (const note of snap.notifications) {
      assert.equal(note.type, 'matchCompleted');
      assert.equal(note.gameId, match.gameId);
    }

    // Each live channel received exactly ONE completion event with the game id.
    assert.equal(chA.received.length, 1);
    assert.equal(chB.received.length, 1);
    assert.equal(chA.received[0].gameId, match.gameId);
    assert.equal(chB.received[0].gameId, match.gameId);
    assert.equal(chA.received[0].payload.opponentUserId, 'bob');
    assert.equal(chB.received[0].payload.opponentUserId, 'alice');

    // A second tick has nothing to pair and must not create a duplicate game.
    const second = await service.tick();
    assert.equal(second.matched.length, 0);
    assert.equal(store.snapshot().games.length, 1);
    assert.equal(chA.received.length, 1, 'no duplicate event on repeat tick');
    assert.equal(chB.received.length, 1);
  });

  test('concurrent tick triggers are serialized and produce exactly one match', async () => {
    const { service, store } = h();
    const chA = service.subscribe('alice');
    const chB = service.subscribe('bob');
    service.enqueue({ userId: 'alice' });
    service.enqueue({ userId: 'bob' });

    const [r1, r2, r3] = await Promise.all([
      service.tick(),
      service.tick(),
      service.tick(),
    ]);
    const totalMatched =
      r1.matched.length + r2.matched.length + r3.matched.length;
    assert.equal(totalMatched, 1);
    assert.equal(store.snapshot().games.length, 1);
    assert.equal(chA.received.length, 1);
    assert.equal(chB.received.length, 1);
  });
});
