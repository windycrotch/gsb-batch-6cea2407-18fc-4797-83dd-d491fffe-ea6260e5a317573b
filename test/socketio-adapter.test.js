'use strict';

const { describe, test, afterEach } = require('node:test');
const assert = require('node:assert/strict');
const { EventEmitter } = require('events');
const { createHarness } = require('./helpers');
const { attachMatchmaking } = require('../matchmaking/socketio-adapter');

/**
 * Minimal socket.io-shaped fakes:
 *  - FakeIO      : server namespace; adapter registers `connection`.
 *  - FakeSocket  : an EventEmitter for client->server events, plus a recording
 *                   `emit` for server->client frames and a `connected` flag.
 * The adapter only uses this surface, so the wiring is fully testable without
 * a real socket.io client. A real socket.io server smoke check lives in
 * examples/socketio-smoke.js.
 */
class FakeSocket extends EventEmitter {
  constructor(id) {
    super();
    this.id = id;
    this.connected = true;
    this.sent = [];
  }

  // server -> client
  emit(event, ...args) {
    this.sent.push({ event, args });
    return this;
  }

  // test simulates client -> server
  receive(event, ...args) {
    return EventEmitter.prototype.emit.call(this, event, ...args);
  }

  sentEvents(eventName) {
    return this.sent.filter(s => s.event === eventName);
  }
}

class FakeIO extends EventEmitter {
  constructor() {
    super();
    this.sockets = [];
  }

  connect(socket) {
    this.sockets.push(socket);
    this.emit('connection', socket);
    return socket;
  }
}

const harnesses = [];
function setup() {
  const harness = createHarness();
  harnesses.push(harness);
  const io = new FakeIO();
  attachMatchmaking(io, harness.service, { logger: harness.logger });
  return { ...harness, io };
}
afterEach(() => {
  for (const harness of harnesses.splice(0)) harness.cleanup();
});

describe('socket.io adapter wiring', () => {
  test('enqueue ack is idempotent and subscribe replays/live-pushes matchCompleted', async () => {
    const { service, io } = setup();
    const alice = io.connect(new FakeSocket('sock-alice'));
    const bob = io.connect(new FakeSocket('sock-bob'));

    // Alice subscribes before the match (live path).
    const subAck = await new Promise(resolve =>
      alice.receive('matchmaking:subscribe', { userId: 'alice' }, resolve)
    );
    assert.equal(subAck.ok, true);
    const subBob = await new Promise(resolve =>
      bob.receive('matchmaking:subscribe', { userId: 'bob' }, resolve)
    );
    assert.equal(subBob.ok, true);

    // Duplicate enqueue over the socket returns the same record via ack.
    const enq1 = await new Promise(resolve =>
      alice.receive(
        'matchmaking:enqueue',
        { userId: 'alice', displayName: 'Alice' },
        resolve
      )
    );
    const enq2 = await new Promise(resolve =>
      alice.receive('matchmaking:enqueue', { userId: 'alice' }, resolve)
    );
    assert.equal(enq1.ok, true);
    assert.equal(enq1.duplicated, false);
    assert.equal(enq2.duplicated, true);
    assert.equal(enq2.record.id, enq1.record.id);

    const enqB = await new Promise(resolve =>
      bob.receive('matchmaking:enqueue', { userId: 'bob' }, resolve)
    );
    assert.equal(enqB.ok, true);

    const round = await service.tick();
    assert.equal(round.matched.length, 1);
    const gameId = round.matched[0].gameId;

    const aliceFrames = alice.sentEvents('matchCompleted');
    const bobFrames = bob.sentEvents('matchCompleted');
    assert.equal(aliceFrames.length, 1);
    assert.equal(bobFrames.length, 1);
    assert.equal(aliceFrames[0].args[0].gameId, gameId);
    assert.equal(bobFrames[0].args[0].gameId, gameId);
    assert.equal(
      aliceFrames[0].args[0].id,
      round.matched[0].notificationIds[0]
    );
    assert.equal(aliceFrames[0].args[0].opponentUserId, 'bob');
  });

  test('subscribe after the match replays the missed event through the socket', async () => {
    const { service, io } = setup();
    service.enqueue({ userId: 'carol' });
    service.enqueue({ userId: 'dave' });
    const round = await service.tick();

    const carol = io.connect(new FakeSocket('sock-carol'));
    const ack = await new Promise(resolve =>
      carol.receive('matchmaking:subscribe', { userId: 'carol' }, resolve)
    );
    assert.equal(ack.ok, true);
    const frames = carol.sentEvents('matchCompleted');
    assert.equal(frames.length, 1);
    assert.equal(frames[0].args[0].gameId, round.matched[0].gameId);
  });

  test('disconnect closes the channel; no further emits reach the dead socket', async () => {
    const { service, io, hub } = setup();
    const alice = io.connect(new FakeSocket('sock-dead'));
    await new Promise(resolve =>
      alice.receive('matchmaking:subscribe', { userId: 'alice' }, resolve)
    );
    service.enqueue({ userId: 'alice' });
    service.enqueue({ userId: 'bob' });
    await service.tick();
    assert.equal(alice.sentEvents('matchCompleted').length, 1);

    // Client disconnects at transport level.
    alice.connected = false;
    alice.receive('disconnect');
    assert.equal(hub.channelCount('alice'), 0);

    // A later publish must not emit on the disconnected socket.
    hub.publish({
      id: 'evt_later',
      seq: 99,
      userSeq: 99,
      userId: 'alice',
      type: 'matchCompleted',
      gameId: 'game_later',
    });
    assert.equal(alice.sentEvents('matchCompleted').length, 1);
  });

  test('invalid subscribe ack returns an error frame instead of throwing', async () => {
    const { io } = setup();
    const socket = io.connect(new FakeSocket('sock-bad'));
    const ack = await new Promise(resolve =>
      socket.receive('matchmaking:subscribe', {}, resolve)
    );
    assert.equal(ack.ok, false);
    assert.equal(ack.code, 'VALIDATION_ERROR');
  });
});
