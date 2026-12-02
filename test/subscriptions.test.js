'use strict';

const { describe, test, afterEach } = require('node:test');
const assert = require('node:assert/strict');
const { createHarness } = require('./helpers');
const {
  SubscriptionHub,
  Channel,
  NotificationDispatcher,
} = require('../matchmaking');

const harnesses = [];
function h() {
  const harness = createHarness();
  harnesses.push(harness);
  return harness;
}
afterEach(() => {
  for (const harness of harnesses.splice(0)) harness.cleanup();
});

describe('scenario 3 — subscription reconnect & notification convergence (订阅重连)', () => {
  test('offline match: a later subscribe replays the missed completion event once', async () => {
    const { service } = h();
    // No subscriber at match time -> notification stays in the durable log/outbox.
    service.enqueue({ userId: 'carol' });
    service.enqueue({ userId: 'dave' });
    const round = await service.tick();
    const gameId = round.matched[0].gameId;
    const carolNoteId = round.matched[0].notificationIds[0];

    const snap = service.snapshot();
    assert.equal(
      snap.pendingNotificationCount,
      2,
      'no live channel -> rows not pushed'
    );

    // Carol subscribes after the fact, with no cursor: full replay.
    const ch1 = service.subscribe('carol');
    assert.equal(ch1.received.length, 1);
    assert.equal(ch1.received[0].id, carolNoteId);
    assert.equal(ch1.received[0].gameId, gameId);

    // Simulate reconnect carrying the Last-Event-ID of the event she got.
    ch1.close('simulated disconnect');
    const ch2 = service.subscribe('carol', { lastEventId: carolNoteId });
    assert.equal(
      ch2.received.length,
      0,
      'cursor says everything up to this event is known'
    );

    // Reconnect WITHOUT cursor (e.g. client lost its cursor): replay again,
    // and the client-side id dedup is what makes the UI idempotent; the server
    // never invents a second notification.
    const ch3 = service.subscribe('carol');
    assert.equal(ch3.received.length, 1);
    assert.equal(
      ch3.received[0].id,
      carolNoteId,
      'same durable event, not a new one'
    );

    // The durable log still contains exactly one notification for carol.
    const history = service.store.listNotificationsForUser('carol', {});
    assert.equal(history.length, 1);
    assert.equal(history[0].gameId, gameId);
  });

  test('live subscriber receives exactly one event; reconnect with cursor gets no duplicate and stays live', async () => {
    const { service, hub } = h();
    const ch = service.subscribe('erin');
    service.subscribe('frank');
    service.enqueue({ userId: 'erin' });
    service.enqueue({ userId: 'frank' });
    await service.tick();
    const erinNote = service.store.listNotificationsForUser('erin', {})[0];

    assert.equal(ch.received.length, 1);
    assert.equal(ch.received[0].id, erinNote.id);
    assert.equal(ch.cursor, erinNote.userSeq);

    // Network blip: close and resubscribe with the last event id.
    ch.close();
    const reconnected = service.subscribe('erin', { lastEventId: erinNote.id });
    assert.equal(
      reconnected.received.length,
      0,
      'cursor covers the event already received'
    );
    assert.equal(
      hub.channelCount('erin'),
      1,
      'old channel detached, new one registered'
    );

    // A genuinely newer event (e.g. a later match after the previous game
    // finished) is delivered live to the reconnected channel, and the old
    // event is never replayed.
    const newer = {
      id: 'evt_future',
      seq: erinNote.seq + 1,
      userSeq: erinNote.userSeq + 1,
      userId: 'erin',
      type: 'matchCompleted',
      gameId: 'game_future',
      payload: { gameId: 'game_future' },
    };
    const stats = hub.publish(newer);
    assert.equal(stats.delivered, 1);
    assert.equal(reconnected.received.length, 1);
    assert.equal(reconnected.received[0].id, 'evt_future');
  });

  test('multiple channels for one user (two devices) each receive the event once', async () => {
    const { service, hub } = h();
    const phone = service.subscribe('alice');
    const laptop = service.subscribe('alice');
    service.subscribe('bob');
    service.enqueue({ userId: 'alice' });
    service.enqueue({ userId: 'bob' });
    await service.tick();

    assert.equal(hub.channelCount('alice'), 2);
    assert.equal(phone.received.length, 1);
    assert.equal(laptop.received.length, 1);
    assert.equal(phone.received[0].id, laptop.received[0].id);
  });

  test('closed channel is never written again and is detached from the hub', () => {
    const hub = new SubscriptionHub();
    let writesToDead = 0;
    const channel = hub.subscribe('alice', {
      send: n => {
        if (channel.closed) writesToDead += 1;
        return true;
      },
    });
    const note = {
      id: 'evt_1',
      userSeq: 1,
      userId: 'alice',
      type: 'matchCompleted',
      gameId: 'g1',
    };

    assert.equal(hub.publish(note).delivered, 1);
    assert.equal(channel.received.length, 1);

    // Subscriber disconnects.
    hub.unsubscribe(channel);
    assert.equal(channel.closed, true);
    assert.equal(hub.totalChannels(), 0);

    // Publishing more events must not call the sink of the closed channel,
    // must not throw, and must count the fan-out as zero.
    const stats = hub.publish({ ...note, id: 'evt_2', userSeq: 2 });
    assert.deepEqual(stats, {
      delivered: 0,
      duplicate: 0,
      closed: 0,
      failed: 0,
    });
    assert.equal(writesToDead, 0);
  });

  test('a sink that throws / returns false closes the channel and publish stays safe', () => {
    const hub = new SubscriptionHub();
    const bad = hub.subscribe('bob', { send: () => false });
    const good = hub.subscribe('bob', { send: () => true });
    const note = {
      id: 'evt_1',
      userSeq: 1,
      userId: 'bob',
      type: 'matchCompleted',
    };

    const stats = hub.publish(note);
    assert.equal(stats.delivered, 1, 'the healthy channel still gets it');
    assert.equal(stats.failed, 1, 'the rejecting channel is counted failed');
    assert.equal(bad.closed, true);
    assert.equal(good.closed, false);
    assert.equal(hub.channelCount('bob'), 1, 'dead channel detached');

    // Further publishes only reach the healthy channel.
    const stats2 = hub.publish({ ...note, id: 'evt_2', userSeq: 2 });
    assert.equal(stats2.delivered, 1);
    assert.equal(stats2.failed, 0);
  });

  test('cursor dedup suppresses overlapping replay/live delivery', () => {
    const channel = new Channel({ userId: 'alice', initialUserSeq: 5 });
    const old = { id: 'evt_old', userSeq: 4, userId: 'alice' };
    const same = { id: 'evt_5', userSeq: 5, userId: 'alice' };
    const fresh = { id: 'evt_6', userSeq: 6, userId: 'alice' };

    assert.equal(channel.offer(old), 'duplicate');
    assert.equal(channel.offer(same), 'duplicate');
    assert.equal(channel.offer(fresh), 'delivered');
    assert.equal(channel.received.length, 1);
    assert.equal(channel.cursor, 6);
  });

  test('outbox dispatcher retries failed publishes and delivers exactly once after recovery', async () => {
    const { service } = h();
    const chA = service.subscribe('alice');
    const chB = service.subscribe('bob');
    service.enqueue({ userId: 'alice' });
    service.enqueue({ userId: 'bob' });

    // Simulate a notification pipeline outage: the publisher throws for the
    // first two delivery attempts, then recovers to the real hub fan-out.
    let attempts = 0;
    const realPublisher = service.dispatcher.publisher;
    service.dispatcher.publisher = note => {
      attempts += 1;
      if (attempts <= 2)
        throw new Error('database notification channel interrupted');
      return realPublisher(note);
    };

    const round = await service.tick();
    assert.equal(
      round.matched.length,
      1,
      'match itself committed despite notify outage'
    );
    assert.equal(
      chA.received.length,
      0,
      'nothing pushed while the pipeline is broken'
    );
    assert.equal(chB.received.length, 0);

    const pending = service.store.listPendingNotifications();
    assert.equal(pending.length, 2);
    assert.ok(pending.every(n => n.attempts >= 1));
    assert.ok(pending[0].lastError.includes('interrupted'));

    // Pipeline recovers; explicit retry flush delivers the backlog.
    service.dispatcher.publisher = realPublisher;
    const summary = service.flushNotifications();
    assert.equal(summary.sent, 2);
    assert.equal(chA.received.length, 1);
    assert.equal(chB.received.length, 1);

    // A redundant flush must not duplicate: per-channel cursors dedup.
    const again = service.flushNotifications();
    assert.equal(again.sent, 0);
    assert.equal(chA.received.length, 1);
    assert.equal(chB.received.length, 1);
  });

  test('recover() is idempotent and flushes pending notifications to current subscribers', async () => {
    const { service } = h();
    service.enqueue({ userId: 'alice' });
    service.enqueue({ userId: 'bob' });
    await service.tick(); // no channels -> pending

    const ch = service.subscribe('alice');
    // Subscribe already replayed alice's event; recover's flush sees the cursor
    // duplicate and marks the row sent without re-delivering.
    const recovery = service.recover();
    assert.equal(recovery.resetClaiming, 0);
    assert.equal(ch.received.length, 1);
    service.recover();
    assert.equal(ch.received.length, 1);
  });

  test('dispatcher with no subscribers leaves rows pending for later resubscribe', () => {
    const store = {
      listPendingNotifications: () => [{ id: 'n1', userId: 'u1', seq: 1 }],
      markNotificationSent: () => {
        throw new Error('should not mark sent');
      },
      recordNotificationAttempt: () => {},
    };
    const dispatcher = new NotificationDispatcher({
      store,
      publisher: () => ({ delivered: 0, duplicate: 0 }),
      logger: { warn() {}, error() {}, log() {} },
    });
    const summary = dispatcher.flush();
    assert.equal(summary.scanned, 1);
    assert.equal(summary.sent, 0);
    assert.equal(summary.noSubscriber, 1);
  });
});
