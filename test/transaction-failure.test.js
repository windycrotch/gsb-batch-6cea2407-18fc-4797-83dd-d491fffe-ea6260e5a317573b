'use strict';

const { describe, test, afterEach } = require('node:test');
const assert = require('node:assert/strict');
const { createHarness } = require('./helpers');
const { InjectedFailure } = require('../matchmaking');

const harnesses = [];
function h() {
  const harness = createHarness();
  harnesses.push(harness);
  return harness;
}
afterEach(() => {
  for (const harness of harnesses.splice(0)) harness.cleanup();
});

/**
 * Scenario 2 — 事务中途失败.
 *
 * For every named failure point inside the pair-finalization transaction we:
 *   1. arm a one-shot fault,
 *   2. run a tick and capture the per-pair error,
 *   3. assert NOTHING was left behind: both queue rows still exist with their
 *      original ids and `queued` status, zero games, zero notifications,
 *      indexes consistent, and no event reached any subscriber,
 *   4. clear the fault and run the next round: the SAME pair is matched,
 *      producing exactly one game total and exactly one event per user.
 */
const FAULT_STEPS = [
  'claim',
  'insertGame',
  'deleteQueue',
  'insertNotifications',
  'commit',
];

for (const step of FAULT_STEPS) {
  test(`mid-transaction fault at "${step}" rolls back fully and the next round re-pairs the pair`, async () => {
    const { service, store } = h();
    const chA = service.subscribe('alice');
    const chB = service.subscribe('bob');
    const enqA = service.enqueue({ userId: 'alice' }).record;
    const enqB = service.enqueue({ userId: 'bob' }).record;

    // Arm a one-shot fault plan: the named step throws exactly once.
    service.faults = { [step]: 1 };

    const failed = await service.tick();
    assert.equal(
      failed.matched.length,
      0,
      'no match reported for failed round'
    );
    assert.equal(failed.errors.length, 1);
    assert.equal(failed.errors[0].step, step);
    assert.equal(failed.errors[0].injected, true);

    // --- no half-written state -------------------------------------------------
    const snap = store.snapshot();
    assert.equal(snap.queue.length, 2, 'both queue records still present');
    const byUser = Object.fromEntries(snap.queue.map(q => [q.userId, q]));
    assert.equal(byUser.alice.id, enqA.id, 'alice record is the original row');
    assert.equal(byUser.bob.id, enqB.id, 'bob record is the original row');
    assert.equal(byUser.alice.status, 'queued', 'status restored to queued');
    assert.equal(byUser.bob.status, 'queued');
    assert.equal(snap.activeKeys.length, 2, 'active-key index intact');
    assert.equal(snap.games.length, 0, 'no orphan game');
    assert.equal(snap.notifications.length, 0, 'no half-written notifications');
    assert.equal(chA.received.length, 0, 'no completion event delivered');
    assert.equal(chB.received.length, 0);

    // Fault budget was consumed (one-shot); ensure it really fired once.
    assert.equal(service.faults[step], 0);

    // --- next round converges --------------------------------------------------
    service.faults = null;
    const retry = await service.tick();
    assert.equal(retry.errors.length, 0);
    assert.equal(retry.matched.length, 1);
    const match = retry.matched[0];
    assert.equal(match.userA, 'alice');
    assert.equal(match.userB, 'bob');
    assert.equal(match.status, 'negotiating');

    const finalSnap = store.snapshot();
    assert.equal(finalSnap.queue.length, 0, 'queue records now both gone');
    assert.equal(finalSnap.games.length, 1, 'exactly one game after retry');
    assert.equal(finalSnap.notifications.length, 2);
    assert.equal(chA.received.length, 1, 'alice receives exactly once');
    assert.equal(chB.received.length, 1, 'bob receives exactly once');
    assert.equal(chA.received[0].gameId, match.gameId);
    assert.equal(chB.received[0].gameId, match.gameId);

    // Yet another round must not re-pair the now-matched users.
    const again = await service.tick();
    assert.equal(again.matched.length, 0);
    assert.equal(store.snapshot().games.length, 1);
    assert.equal(chA.received.length, 1);
    assert.equal(chB.received.length, 1);
  });
}

test('persistent fault that keeps failing never leaves orphans and recovers once cleared', async () => {
  const { service, store } = h();
  service.enqueue({ userId: 'alice' });
  service.enqueue({ userId: 'bob' });

  // Fail at game insertion on EVERY attempt until cleared.
  service.faults = step => step === 'insertGame';

  for (let i = 0; i < 3; i += 1) {
    const round = await service.tick();
    assert.equal(round.matched.length, 0);
    assert.equal(round.errors.length, 1);
    assert.equal(round.errors[0].step, 'insertGame');
    assert.equal(store.snapshot().games.length, 0);
    assert.equal(store.snapshot().queue.length, 2);
  }

  service.faults = null;
  const ok = await service.tick();
  assert.equal(ok.matched.length, 1);
  assert.equal(store.snapshot().games.length, 1);
  assert.equal(store.snapshot().queue.length, 0);
});

test('one failing pair does not block an independent pair in the same round', async () => {
  const { service, store } = h();
  service.enqueue({ userId: 'alice' });
  service.enqueue({ userId: 'bob' });
  service.enqueue({ userId: 'carol' });
  service.enqueue({ userId: 'dave' });

  // Fail the first pair (alice+bob, FIFO order) at deleteQueue once.
  service.faults = { deleteQueue: 1 };
  const round = await service.tick();

  assert.equal(round.errors.length, 1);
  assert.equal(round.errors[0].userA, 'alice');
  // The second pair was finalized in its own transaction and committed.
  assert.equal(round.matched.length, 1);
  assert.equal(round.matched[0].userA, 'carol');
  assert.equal(round.matched[0].userB, 'dave');

  const snap = store.snapshot();
  assert.equal(snap.games.length, 1);
  assert.deepEqual(
    snap.queue.map(q => q.userId).sort(),
    ['alice', 'bob'],
    'failed pair still queued for next round'
  );

  // Retry round pairs the failed pair; total games = 2.
  const retry = await service.tick();
  assert.equal(retry.matched.length, 1);
  assert.equal(retry.matched[0].userA, 'alice');
  assert.equal(store.snapshot().games.length, 2);
  assert.equal(store.snapshot().queue.length, 0);
});

test('InjectedFailure is the only fault type surfaced with a step', () => {
  const error = new InjectedFailure('insertGame');
  assert.equal(error.name, 'InjectedFailure');
  assert.equal(error.step, 'insertGame');
});
