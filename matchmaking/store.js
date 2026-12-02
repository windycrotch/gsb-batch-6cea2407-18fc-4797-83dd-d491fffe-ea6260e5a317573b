'use strict';

/**
 * Matchmaking persistence layer.
 *
 * Two implementations share the same transaction semantics:
 *
 *  - MemoryStore:   in-process tables with an undo-log transaction. Every
 *                   mutation performed inside `runInTransaction` is recorded
 *                   as a compensating action; throwing inside the callback
 *                   rolls the whole transaction back. Used by the fault
 *                   injection tests and by the demo.
 *
 *  - PersistentStore: extends MemoryStore and atomically snapshots the whole
 *                   state to a JSON file (temp file + fsync + rename) after
 *                   each successful transaction. Reopening the directory
 *                   simulates a matcher process restart. A failed snapshot
 *                   rolls the in-memory transaction back too, so memory and
 *                   disk never diverge across a failed commit.
 *
 * The store intentionally speaks only plain records + maps so the same
 * transaction boundary can later be backed by Postgres/SQLite (the service
 * only relies on the Transaction methods below).
 */

const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

const QUEUE_STATUS = Object.freeze({
  QUEUED: 'queued', // waiting to be paired
  CLAIMING: 'claiming', // claimed by an in-flight match attempt (always resolved atomically)
});

const GAME_STATUS = Object.freeze({
  NEGOTIATING: 'negotiating', // the state the task requires every created game to be in
  PLAYING: 'playing',
});

const ACTIVE_GAME_STATUSES = new Set([
  GAME_STATUS.NEGOTIATING,
  GAME_STATUS.PLAYING,
]);

function randomId(prefix) {
  return `${prefix}_${crypto.randomBytes(12).toString('hex')}`;
}

function activeQueueKey(queueId, userId) {
  return `${queueId}\u0000${userId}`;
}

class MatchmakingError extends Error {
  constructor(code, message) {
    super(message);
    this.name = 'MatchmakingError';
    this.code = code;
  }
}

class ValidationError extends MatchmakingError {
  constructor(message) {
    super('VALIDATION_ERROR', message);
  }
}

class UniqueViolation extends MatchmakingError {
  constructor(key) {
    super(
      'UNIQUE_VIOLATION',
      `active queue record already exists for key ${JSON.stringify(key)}`
    );
    this.key = key;
  }
}

/** Thrown by fault-injection plans to simulate a step failing mid-transaction. */
class InjectedFailure extends Error {
  constructor(step, detail) {
    super(`injected failure at step "${step}"${detail ? `: ${detail}` : ''}`);
    this.name = 'InjectedFailure';
    this.step = step;
  }
}

function createEmptyState() {
  return {
    version: 1,
    // id -> QueueEntry { id, queueId, userId, displayName, status, createdAt, claimAttemptId? }
    queue: new Map(),
    // id -> Game { id, queueId, userA, userB, nameA, nameB, status, attemptId, createdAt }
    games: new Map(),
    // id -> Notification (transactional outbox / durable event log)
    // { id, seq, userSeq, userId, type, gameId, payload, state, attempts, lastError, createdAt, sentAt? }
    notifications: new Map(),
    // activeQueueKey(queueId,userId) -> queueEntryId  (unique active record per user per queue)
    activeKeys: new Map(),
    // userId -> Map<gameId, true>  (defence against re-pairing a user who already has a live game)
    userGameIndex: new Map(),
    // userId -> highest per-user sequence assigned
    userSeq: new Map(),
    // global monotonic notification sequence
    globalSeq: 0,
  };
}

/**
 * A transaction handle. All writes are applied immediately to the shared
 * state (so reads inside the tx see own writes) but every primitive records
 * a compensating action in `undo`. `rollback()` replays the compensations in
 * reverse order; `commit()` discards the undo log.
 */
class Transaction {
  constructor(state) {
    this.state = state;
    this.undo = [];
    this.done = false;
  }

  /** Discard all staged writes by replaying compensations in reverse order. */
  rollback() {
    if (this.done) return;
    this.done = true;
    for (let i = this.undo.length - 1; i >= 0; i -= 1) {
      try {
        this.undo[i]();
      } catch {
        // A compensation failure must not mask the original transaction error.
      }
    }
    this.undo.length = 0;
  }

  /** Success: the writes are committed (state already mutated); drop undo log. */
  commit() {
    if (this.done) return;
    this.done = true;
    this.undo.length = 0;
  }

  _restoreMapEntry(map, key, hadPrevious, previous) {
    if (hadPrevious) map.set(key, previous);
    else map.delete(key);
  }

  _put(map, key, value) {
    const had = map.has(key);
    const previous = map.get(key);
    map.set(key, value);
    this.undo.push(() => this._restoreMapEntry(map, key, had, previous));
  }

  _remove(map, key) {
    const had = map.has(key);
    const previous = map.get(key);
    if (had) map.delete(key);
    this.undo.push(() => {
      if (had) map.set(key, previous);
    });
  }

  _setValue(holder, key, value) {
    const had = holder.has(key);
    const previous = holder.get(key);
    holder.set(key, value);
    this.undo.push(() => this._restoreMapEntry(holder, key, had, previous));
  }

  // ---- queue ----------------------------------------------------------------

  findActiveQueueEntry(queueId, userId) {
    const key = activeQueueKey(queueId, userId);
    const id = this.state.activeKeys.get(key);
    return id ? this.state.queue.get(id) || null : null;
  }

  getQueueEntry(id) {
    return this.state.queue.get(id) || null;
  }

  insertQueueEntry(record) {
    const key = activeQueueKey(record.queueId, record.userId);
    if (this.state.activeKeys.has(key)) {
      throw new UniqueViolation(key);
    }
    this._put(this.state.queue, record.id, record);
    this._put(this.state.activeKeys, key, record.id);
    return record;
  }

  /** Conditional state transition queued -> claiming. Returns false if the row is no longer queued. */
  claimQueueEntry(id, attemptId) {
    const current = this.state.queue.get(id);
    if (!current || current.status !== QUEUE_STATUS.QUEUED) return false;
    const next = {
      ...current,
      status: QUEUE_STATUS.CLAIMING,
      claimAttemptId: attemptId,
    };
    this._put(this.state.queue, id, next);
    return true;
  }

  deleteQueueEntry(id) {
    const current = this.state.queue.get(id);
    if (!current) return;
    const key = activeQueueKey(current.queueId, current.userId);
    this._remove(this.state.queue, id);
    if (this.state.activeKeys.get(key) === id) {
      this._remove(this.state.activeKeys, key);
    }
  }

  listQueuedEntries() {
    return [...this.state.queue.values()]
      .filter(e => e.status === QUEUE_STATUS.QUEUED)
      .sort(
        (a, b) =>
          a.createdAt - b.createdAt || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0)
      );
  }

  /** Recovery helper: a crashed/aborted attempt can never leave 'claiming' behind under the atomic protocol, but reset defensively. */
  resetClaimingEntries() {
    let count = 0;
    for (const entry of [...this.state.queue.values()]) {
      if (entry.status === QUEUE_STATUS.CLAIMING) {
        this._put(this.state.queue, entry.id, {
          ...entry,
          status: QUEUE_STATUS.QUEUED,
          claimAttemptId: null,
        });
        count += 1;
      }
    }
    return count;
  }

  // ---- games ----------------------------------------------------------------

  insertGame(game) {
    if (this.state.games.has(game.id)) {
      throw new MatchmakingError(
        'DUPLICATE_GAME',
        `game already exists: ${game.id}`
      );
    }
    this._put(this.state.games, game.id, game);
    for (const userId of [game.userA, game.userB]) {
      let index = this.state.userGameIndex.get(userId);
      if (!index) {
        index = new Map();
        this._put(this.state.userGameIndex, userId, index);
      }
      if (!index.has(game.id)) {
        // `_put` records undo that removes just this game key from the nested
        // index (and restores the whole nested map if it was newly created).
        this._put(index, game.id, true);
      }
    }
    return game;
  }

  hasActiveGameForUser(userId) {
    const index = this.state.userGameIndex.get(userId);
    if (!index) return false;
    for (const gameId of index.keys()) {
      const game = this.state.games.get(gameId);
      if (game && ACTIVE_GAME_STATUSES.has(game.status)) return true;
    }
    return false;
  }

  getGame(id) {
    return this.state.games.get(id) || null;
  }

  // ---- notifications / outbox ----------------------------------------------

  insertNotification(input) {
    // Global sequence (plain counter, compensated explicitly for rollback).
    const seq = this.state.globalSeq + 1;
    const previousGlobalSeq = this.state.globalSeq;
    this.state.globalSeq = seq;
    this.undo.push(() => {
      this.state.globalSeq = previousGlobalSeq;
    });

    const previousUserSeq = this.state.userSeq.get(input.userId) || 0;
    const userSeq = previousUserSeq + 1;
    this._put(this.state.userSeq, input.userId, userSeq);

    const notification = {
      id: input.id,
      seq,
      userSeq,
      userId: input.userId,
      type: input.type || 'matchCompleted',
      gameId: input.gameId,
      payload: input.payload || {},
      state: 'pending', // pending | sent
      attempts: 0,
      lastError: null,
      createdAt: input.createdAt || Date.now(),
      sentAt: null,
    };
    this._put(this.state.notifications, notification.id, notification);
    return notification;
  }

  getNotificationById(id) {
    return this.state.notifications.get(id) || null;
  }

  listNotificationsForUser(userId, { afterUserSeq = 0 } = {}) {
    return [...this.state.notifications.values()]
      .filter(n => n.userId === userId && n.userSeq > afterUserSeq)
      .sort((a, b) => a.userSeq - b.userSeq);
  }

  listPendingNotifications() {
    return [...this.state.notifications.values()]
      .filter(n => n.state === 'pending')
      .sort((a, b) => a.seq - b.seq);
  }

  markNotificationSent(id, at = Date.now()) {
    const current = this.state.notifications.get(id);
    if (!current) return null;
    this._put(this.state.notifications, id, {
      ...current,
      state: 'sent',
      sentAt: at,
    });
    return this.state.notifications.get(id);
  }

  recordNotificationAttempt(id, errorMessage, at = Date.now()) {
    const current = this.state.notifications.get(id);
    if (!current) return null;
    this._put(this.state.notifications, id, {
      ...current,
      attempts: current.attempts + 1,
      lastError: errorMessage || 'unknown error',
      lastAttemptAt: at,
    });
    return this.state.notifications.get(id);
  }

  // ---- introspection --------------------------------------------------------

  snapshot() {
    return {
      queue: [...this.state.queue.values()],
      games: [...this.state.games.values()],
      notifications: [...this.state.notifications.values()],
      activeKeys: [...this.state.activeKeys.entries()].map(([key, id]) => ({
        key,
        queueEntryId: id,
      })),
      userSeq: Object.fromEntries(this.state.userSeq.entries()),
      globalSeq: this.state.globalSeq,
    };
  }
}

class MemoryStore {
  constructor(options = {}) {
    this.state = createEmptyState();
    this.onCommit = options.onCommit || null;
  }

  /**
   * Run `fn(tx)` atomically. Sync callbacks only (the service is fully
   * synchronous inside a match finalize). A throw rolls every write back.
   */
  runInTransaction(fn) {
    const tx = new Transaction(this.state);
    let result;
    try {
      result = fn(tx);
      if (result && typeof result.then === 'function') {
        return result.then(
          value => {
            this._commit(tx);
            return value;
          },
          error => {
            tx.rollback();
            throw error;
          }
        );
      }
      this._commit(tx);
      return result;
    } catch (error) {
      tx.rollback();
      throw error;
    }
  }

  _commit(tx) {
    if (this.onCommit) this.onCommit();
    tx.commit();
  }

  // Convenience read methods (outside a transaction; the service reads first
  // and re-validates inside the transaction).
  findActiveQueueEntry(queueId, userId) {
    return new Transaction(this.state).findActiveQueueEntry(queueId, userId);
  }

  getQueueEntry(id) {
    return this.state.queue.get(id) || null;
  }

  listQueuedEntries() {
    return new Transaction(this.state).listQueuedEntries();
  }

  listPendingNotifications() {
    return new Transaction(this.state).listPendingNotifications();
  }

  listNotificationsForUser(userId, opts) {
    return new Transaction(this.state).listNotificationsForUser(userId, opts);
  }

  getNotificationById(id) {
    return this.state.notifications.get(id) || null;
  }

  markNotificationSent(id) {
    return new Transaction(this.state).markNotificationSent(id);
  }

  recordNotificationAttempt(id, message) {
    return new Transaction(this.state).recordNotificationAttempt(id, message);
  }

  resetClaimingEntries() {
    return this.runInTransaction(tx => tx.resetClaimingEntries());
  }

  snapshot() {
    return new Transaction(this.state).snapshot();
  }

  /** Replace all state from a serialized snapshot (used by PersistentStore reopen). */
  importState(json) {
    const state = createEmptyState();
    for (const entry of json.queue || []) state.queue.set(entry.id, entry);
    for (const game of json.games || []) state.games.set(game.id, game);
    for (const note of json.notifications || [])
      state.notifications.set(note.id, note);
    for (const [key, id] of json.activeKeys || [])
      state.activeKeys.set(key, id);
    for (const [userId, gameIds] of Object.entries(json.userGameIndex || {})) {
      state.userGameIndex.set(
        userId,
        new Map((gameIds || []).map(gid => [gid, true]))
      );
    }
    for (const [userId, seq] of Object.entries(json.userSeq || {})) {
      state.userSeq.set(userId, seq);
    }
    state.globalSeq = json.globalSeq || 0;
    this.state = state;
    return this;
  }

  exportJSON() {
    return JSON.stringify(
      {
        version: 1,
        globalSeq: this.state.globalSeq,
        userSeq: Object.fromEntries(this.state.userSeq.entries()),
        queue: [...this.state.queue.values()],
        games: [...this.state.games.values()],
        notifications: [...this.state.notifications.values()],
        activeKeys: [...this.state.activeKeys.entries()],
        userGameIndex: [...this.state.userGameIndex.entries()].map(
          ([userId, index]) => [userId, [...index.keys()]]
        ),
      },
      null,
      2
    );
  }
}

/**
 * File-backed store for restart tests / local persistence.
 * Commit = write temp file + fsync + atomic rename over `matchmaking-state.json`.
 */
class PersistentStore extends MemoryStore {
  constructor(dir, options = {}) {
    super({
      onCommit: () => {
        this.persistSnapshot();
      },
    });
    this.dir = dir;
    this.filePath = path.join(dir, 'matchmaking-state.json');
    this.writeCounter = 0;
    fs.mkdirSync(dir, { recursive: true });
    if (fs.existsSync(this.filePath)) {
      const json = JSON.parse(fs.readFileSync(this.filePath, 'utf8'));
      this.importState(json);
    }
  }

  persistSnapshot() {
    this.writeCounter += 1;
    const tmp = `${this.filePath}.tmp-${process.pid}-${this.writeCounter}`;
    const json = this.exportJSON();
    const fd = fs.openSync(tmp, 'w');
    try {
      fs.writeSync(fd, json);
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
    fs.renameSync(tmp, this.filePath);
    return this.filePath;
  }

  static open(dir, options) {
    return new PersistentStore(dir, options);
  }
}

module.exports = {
  QUEUE_STATUS,
  GAME_STATUS,
  ACTIVE_GAME_STATUSES,
  randomId,
  activeQueueKey,
  MatchmakingError,
  ValidationError,
  UniqueViolation,
  InjectedFailure,
  Transaction,
  MemoryStore,
  PersistentStore,
};
