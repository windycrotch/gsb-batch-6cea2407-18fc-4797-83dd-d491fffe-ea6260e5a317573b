'use strict';

/**
 * MatchmakingService — the convergence point for the whole match flow.
 *
 * End-to-end invariant:
 *
 *   enqueue (idempotent per (queueId,userId))
 *      -> tick pairs FIFO entries
 *      -> ONE transaction per pair does, atomically:
 *           re-validate both rows are still `queued`
 *           conditional claim (queued -> claiming)
 *           insert the negotiating game
 *           hard-delete BOTH queue records
 *           append TWO durable matchCompleted notifications (outbox + log)
 *         any fault at any step rolls the whole transaction back, so there is
 *         never an orphan game, never a half-deleted queue row.
 *      -> after commit the outbox dispatcher pushes to live channels; failures
 *         leave rows pending for retry.
 *      -> subscribe() registers the channel first and replays the durable log
 *         after the client's Last-Event-ID cursor; per-channel cursor dedup
 *         makes replay + live push overlap-free.
 *      -> recover() (also run at process start) resets stale claims and flushes
 *         pending notifications. PersistentStore reload makes restart safe:
 *         committed games/queue-deletes are already on disk, so a restarted
 *         matcher never re-pairs a created game.
 */

const {
  MemoryStore,
  InjectedFailure,
  ValidationError,
  randomId,
} = require('./store');
const { SubscriptionHub, NotificationDispatcher } = require('./hub');

const DEFAULT_QUEUE_ID = 'default';
const MATCH_EVENT_TYPE = 'matchCompleted';

const noopLogger = { log() {}, info() {}, warn() {}, error() {}, debug() {} };

class MatchmakingService {
  constructor(options = {}) {
    this.store = options.store || new MemoryStore();
    this.hub = options.hub || new SubscriptionHub();
    this.logger = options.logger || noopLogger;
    this.clock =
      typeof options.clock === 'function' ? options.clock : () => Date.now();
    this.ids = options.ids || {
      queue: () => randomId('q'),
      game: () => randomId('game'),
      notification: () => randomId('evt'),
      attempt: () => randomId('att'),
    };
    this.dispatcher =
      options.dispatcher ||
      new NotificationDispatcher({
        store: this.store,
        hub: this.hub,
        logger: this.logger,
      });

    /**
     * Fault plan for chaos tests:
     *   { insertGame: 1, deleteQueue: 1 }  -> throw at that step N times
     *   (step names: finalize:start | claim | insertGame | deleteQueue |
     *    insertNotifications | commit)
     * or a function (step, ctx) => true to inject on demand.
     */
    this.faults = null;

    // Serializes ticks within this process so two timer/API triggers cannot
    // run pairing concurrently. Cross-process safety comes from the
    // conditional claim + unique constraints in the store transaction.
    this._tickChain = Promise.resolve();
    this._timer = null;
    this._stopped = false;
  }

  // ---------------------------------------------------------------- enqueue

  /**
   * Idempotent enqueue. Repeated submission by the same user in the same queue
   * returns the EXISTING queue record (`duplicated: true`) instead of adding
   * a row. The unique active-key index plus an in-tx re-check also closes the
   * concurrent-submit race.
   */
  enqueue(input) {
    const userId = input && input.userId;
    const queueId = (input && input.queueId) || DEFAULT_QUEUE_ID;
    if (typeof userId !== 'string' || userId.trim() === '') {
      throw new ValidationError('enqueue requires a non-empty string userId');
    }
    const normalizedUserId = userId.trim();
    const displayName = (input && (input.displayName || input.name)) || null;

    const existing = this.store.findActiveQueueEntry(queueId, normalizedUserId);
    if (existing) {
      return { ok: true, duplicated: true, record: existing };
    }

    try {
      return this.store.runInTransaction(tx => {
        const raced = tx.findActiveQueueEntry(queueId, normalizedUserId);
        if (raced) {
          return { ok: true, duplicated: true, record: raced };
        }
        const record = tx.insertQueueEntry({
          id: this.ids.queue(),
          queueId,
          userId: normalizedUserId,
          displayName,
          status: 'queued',
          createdAt: this.clock(),
        });
        return { ok: true, duplicated: false, record };
      });
    } catch (error) {
      // Unique-violation race (e.g. two processes enqueuing the same user):
      // settle on the record that won.
      if (error && error.code === 'UNIQUE_VIOLATION') {
        const winner = this.store.findActiveQueueEntry(
          queueId,
          normalizedUserId
        );
        if (winner) return { ok: true, duplicated: true, record: winner };
      }
      throw error;
    }
  }

  /** Leave the queue (client cancel / disconnect before match). */
  cancel(input) {
    const userId = input && input.userId;
    const queueId = (input && input.queueId) || DEFAULT_QUEUE_ID;
    if (typeof userId !== 'string' || userId.trim() === '') {
      throw new ValidationError('cancel requires a non-empty string userId');
    }
    const removed = this.store.runInTransaction(tx => {
      const entry = tx.findActiveQueueEntry(queueId, userId.trim());
      if (!entry) return null;
      tx.deleteQueueEntry(entry.id);
      return entry;
    });
    return { ok: true, removed: Boolean(removed), record: removed };
  }

  // ------------------------------------------------------------------ match

  /**
   * Run one pairing round. Safe to call repeatedly / concurrently: calls are
   * serialized and each pair is finalized in its own atomic transaction.
   * A failing pair is recorded in `errors`; its queue rows stay intact and
   * the next round retries them.
   */
  tick() {
    const run = this._tickChain.then(() => this._tickOnce());
    // Keep the chain alive even if a tick rejects (it normally never does).
    this._tickChain = run.then(
      () => undefined,
      () => undefined
    );
    return run;
  }

  async _tickOnce() {
    const entries = this.store.listQueuedEntries();
    const byQueue = new Map();
    for (const entry of entries) {
      if (!byQueue.has(entry.queueId)) byQueue.set(entry.queueId, []);
      byQueue.get(entry.queueId).push(entry);
    }

    const matched = [];
    const errors = [];
    for (const [queueId, queueEntries] of byQueue) {
      for (let i = 0; i + 1 < queueEntries.length; i += 2) {
        const [a, b] = [queueEntries[i], queueEntries[i + 1]];
        try {
          const result = this._finalizePair(a, b);
          if (result) matched.push(result);
        } catch (error) {
          errors.push({
            queueId,
            userA: a.userId,
            userB: b.userId,
            step: error && error.step ? error.step : null,
            injected: error && error.name === 'InjectedFailure',
            message: error && error.message,
          });
          this.logger.warn(
            'pair finalization failed; queue records preserved for retry',
            {
              queueId,
              userA: a.userId,
              userB: b.userId,
              error: error && error.message,
            }
          );
        }
      }
    }
    return { scanned: entries.length, matched, errors };
  }

  _fault(step, ctx) {
    const plan = this.faults;
    if (!plan) return;
    if (typeof plan === 'function') {
      if (plan(step, ctx) === true) throw new InjectedFailure(step);
      return;
    }
    const remaining = plan[step];
    if (typeof remaining === 'number' && remaining > 0) {
      plan[step] = remaining - 1;
      throw new InjectedFailure(step);
    }
  }

  _finalizePair(entryA, entryB) {
    const attemptId = this.ids.attempt();
    let outcome = null;

    this.store.runInTransaction(tx => {
      this._fault('finalize:start', { entryA: entryA.id, entryB: entryB.id });

      // Re-read under the transaction and re-validate everything. Snapshot
      // objects from the tick listing may be stale after a prior round.
      const a = tx.getQueueEntry(entryA.id);
      const b = tx.getQueueEntry(entryB.id);
      if (!a || !b) return; // one side was cancelled/removed concurrently
      if (a.status !== 'queued' || b.status !== 'queued') return;
      if (a.queueId !== b.queueId) return;

      // Restart / stale-state guard: never create a second game for a user
      // that already has a live (negotiating/playing) game.
      if (
        tx.hasActiveGameForUser(a.userId) ||
        tx.hasActiveGameForUser(b.userId)
      ) {
        this.logger.info('skip pairing: user already has an active game', {
          queueId: a.queueId,
          users: [a.userId, b.userId],
        });
        return;
      }

      this._fault('claim', { attemptId });
      if (!tx.claimQueueEntry(a.id, attemptId)) return;
      if (!tx.claimQueueEntry(b.id, attemptId)) return;

      const now = this.clock();
      this._fault('insertGame', { attemptId });
      const game = tx.insertGame({
        id: this.ids.game(),
        queueId: a.queueId,
        userA: a.userId,
        userB: b.userId,
        nameA: a.displayName,
        nameB: b.displayName,
        status: 'negotiating',
        attemptId,
        createdAt: now,
      });

      this._fault('deleteQueue', { gameId: game.id });
      tx.deleteQueueEntry(a.id);
      tx.deleteQueueEntry(b.id);

      this._fault('insertNotifications', { gameId: game.id });
      const commonPayload = {
        gameId: game.id,
        queueId: game.queueId,
        status: game.status,
        createdAt: now,
      };
      const noteA = tx.insertNotification({
        id: this.ids.notification(),
        userId: a.userId,
        type: MATCH_EVENT_TYPE,
        gameId: game.id,
        createdAt: now,
        payload: {
          ...commonPayload,
          side: 'A',
          opponentUserId: b.userId,
          opponentName: b.displayName,
        },
      });
      const noteB = tx.insertNotification({
        id: this.ids.notification(),
        userId: b.userId,
        type: MATCH_EVENT_TYPE,
        gameId: game.id,
        createdAt: now,
        payload: {
          ...commonPayload,
          side: 'B',
          opponentUserId: a.userId,
          opponentName: a.displayName,
        },
      });

      // A fault here simulates commit failure: the wrapper rolls everything
      // back (including the persistent snapshot write, for PersistentStore).
      this._fault('commit', { attemptId });

      outcome = {
        gameId: game.id,
        queueId: game.queueId,
        status: game.status,
        userA: a.userId,
        userB: b.userId,
        attemptId,
        notificationIds: [noteA.id, noteB.id],
        notificationUserSeqs: [noteA.userSeq, noteB.userSeq],
        game,
      };
    });

    if (!outcome) return null;

    // Commit succeeded. Notification delivery is a separate, retriable phase
    // (transactional outbox): a dispatch failure must never undo the match.
    try {
      this.dispatcher.flush();
    } catch (error) {
      this.logger.warn(
        'post-commit dispatch failed; outbox rows remain pending',
        {
          error: error && error.message,
        }
      );
    }
    return outcome;
  }

  // ------------------------------------------------------------ subscription

  /**
   * Subscribe a user to match events.
   *
   * @param {string} userId
   * @param {object} [opts]
   * @param {string} [opts.lastEventId]  Last SSE event id the client processed
   *        (the notification id); replay starts after its per-user sequence.
   * @param {function} [opts.send]      Optional transport sink `(n, ch) => boolean`
   * @param {function} [opts.onClose]
   * @returns {Channel}
   */
  subscribe(userId, opts = {}) {
    if (typeof userId !== 'string' || userId.trim() === '') {
      throw new ValidationError('subscribe requires a non-empty string userId');
    }
    const normalizedUserId = userId.trim();

    let initialUserSeq = 0;
    if (opts.lastEventId) {
      const cursorNote = this.store.getNotificationById(opts.lastEventId);
      if (cursorNote && cursorNote.userId === normalizedUserId) {
        initialUserSeq = cursorNote.userSeq;
      }
      // Unknown/stale cursor id => start from 0 and replay the whole log; the
      // client dedups by event id. This is the "re-subscribe makes up missed
      // notifications" path.
    }

    // Register first ...
    const channel = this.hub.subscribe(normalizedUserId, {
      id: opts.channelId,
      initialUserSeq,
      send: opts.send,
      onClose: opts.onClose,
    });

    // ... then replay the durable backlog through the same cursor-deduplicated
    // offer path used by live publish.
    const backlog = this.store.listNotificationsForUser(normalizedUserId, {
      afterUserSeq: channel.cursor,
    });
    for (const notification of backlog) {
      channel.offer(notification);
    }
    return channel;
  }

  /** Retry pushing all pending outbox rows (e.g. after a notification outage). */
  flushNotifications() {
    return this.dispatcher.flush();
  }

  // ----------------------------------------------------------------- recover

  /**
   * Startup / restart reconciliation. Idempotent and safe to call any time.
   * Returns what it repaired.
   */
  recover() {
    const resetClaiming = this.store.resetClaimingEntries();
    const dispatch = this.dispatcher.flush();
    const snapshot = this.store.snapshot();
    this.logger.info('matchmaking recovered', {
      resetClaiming,
      pendingNotifications: dispatch.scanned,
      queued: snapshot.queue.length,
      games: snapshot.games.length,
    });
    return { resetClaiming, dispatch, snapshot };
  }

  /** Start a periodic matching loop (optional; tests call tick() directly). */
  start({ intervalMs = 500, runImmediately = true } = {}) {
    if (this._timer) return this;
    this._stopped = false;
    this.recover();
    if (runImmediately) {
      this.tick().catch(error =>
        this.logger.error('initial tick failed', { error: error.message })
      );
    }
    this._timer = setInterval(() => {
      if (this._stopped) return;
      this.tick().catch(error =>
        this.logger.error('scheduled tick failed', { error: error.message })
      );
    }, intervalMs);
    // Do not keep the process alive solely for the timer when embedded in tests.
    if (typeof this._timer.unref === 'function') this._timer.unref();
    return this;
  }

  stop() {
    this._stopped = true;
    if (this._timer) {
      clearInterval(this._timer);
      this._timer = null;
    }
    return this;
  }

  close() {
    this.stop();
    this.hub.closeAll('service closed');
  }

  // -------------------------------------------------------------- introspect

  snapshot() {
    const state = this.store.snapshot();
    return {
      queue: state.queue,
      games: state.games,
      notifications: state.notifications,
      queueCount: state.queue.length,
      gameCount: state.games.length,
      notificationCount: state.notifications.length,
      pendingNotificationCount: state.notifications.filter(
        n => n.state === 'pending'
      ).length,
      channels: this.hub.totalChannels(),
    };
  }
}

module.exports = {
  MatchmakingService,
  DEFAULT_QUEUE_ID,
  MATCH_EVENT_TYPE,
};
