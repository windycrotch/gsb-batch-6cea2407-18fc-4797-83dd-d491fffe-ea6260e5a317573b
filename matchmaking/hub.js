'use strict';

/**
 * Subscription layer for match-completion notifications.
 *
 * Guarantees implemented here:
 *  - A channel has a per-user monotonic cursor (`userSeq`). Every notification
 *    offered to a channel with `userSeq <= cursor` is a duplicate and is
 *    suppressed, so replay + live push can never deliver the same event twice
 *    to the same subscription epoch.
 *  - `Channel#offer` is the ONLY write path. A closed channel never accepts
 *    writes; a sink that throws or returns false closes the channel and it is
 *    detached from the hub immediately. The hub never writes to a channel
 *    after the subscriber has gone away.
 *  - `SubscriptionHub#subscribe` registers the channel BEFORE the service
 *    replays the durable backlog, so no event can fall through the gap between
 *    "replay" and "live delivery".
 */

const crypto = require('crypto');

function noop() {}

class Channel {
  /**
   * @param {object} opts
   * @param {string} opts.userId
   * @param {string} [opts.id]
   * @param {number} [opts.initialUserSeq=0]  cursor derived from Last-Event-ID
   * @param {(notification: object, channel: Channel) => (boolean|void)} [opts.send]
   *        Optional synchronous sink (e.g. SSE `res.write`). Return false or
   *        throw to signal the transport is gone. When omitted the channel
   *        buffers events for pull-style consumers / tests.
   * @param {(channel: Channel, reason?: Error|string) => void} [opts.onClose]
   */
  constructor(opts) {
    this.id = opts.id || `ch_${crypto.randomBytes(8).toString('hex')}`;
    this.userId = opts.userId;
    this.closed = false;
    this.cursorUserSeq = Number.isInteger(opts.initialUserSeq)
      ? opts.initialUserSeq
      : 0;
    this._send = typeof opts.send === 'function' ? opts.send : null;
    this._onClose = typeof opts.onClose === 'function' ? opts.onClose : noop;

    // Pull buffer + waiters for the default in-process transport.
    this.buffer = [];
    this.waiters = [];

    // Every notification accepted by this channel (convenience for tests and
    // for the demo's assertions).
    this.received = [];

    this.closeReason = null;
  }

  get cursor() {
    return this.cursorUserSeq;
  }

  setCursor(userSeq) {
    if (Number.isInteger(userSeq) && userSeq > this.cursorUserSeq) {
      this.cursorUserSeq = userSeq;
    }
  }

  /**
   * Offer one durable notification to this channel.
   * @returns {'delivered'|'duplicate'|'closed'|'failed'}
   */
  offer(notification) {
    if (this.closed) return 'closed';
    if (
      notification &&
      Number.isInteger(notification.userSeq) &&
      notification.userSeq <= this.cursorUserSeq
    ) {
      return 'duplicate';
    }

    try {
      if (this._send) {
        const accepted = this._send(notification, this);
        if (accepted === false) {
          throw new Error('transport sink rejected the write (returned false)');
        }
      } else {
        this.buffer.push(notification);
        const waiter = this.waiters.shift();
        if (waiter) waiter(notification);
      }
      this.received.push(notification);
      if (notification && Number.isInteger(notification.userSeq)) {
        this.setCursor(notification.userSeq);
      }
      return 'delivered';
    } catch (error) {
      this.close(error);
      return 'failed';
    }
  }

  /** Pull the next buffered notification (default transport only). */
  next() {
    if (this.buffer.length > 0) return Promise.resolve(this.buffer.shift());
    return new Promise(resolve => {
      this.waiters.push(resolve);
    });
  }

  /** Drain currently buffered notifications without waiting. */
  drain() {
    const items = this.buffer.splice(0, this.buffer.length);
    return items;
  }

  close(reason) {
    if (this.closed) return;
    this.closed = true;
    this.closeReason = reason || null;
    // Release any pull consumer waiting on a dead channel with `null` (end).
    while (this.waiters.length > 0) {
      const waiter = this.waiters.shift();
      try {
        waiter(null);
      } catch {
        /* consumer gone */
      }
    }
    try {
      this._onClose(this, reason);
    } catch {
      /* close hooks must not break teardown */
    }
  }
}

class SubscriptionHub {
  constructor() {
    /** @type {Map<string, Channel>} channelId -> channel */
    this.channels = new Map();
    /** @type {Map<string, Set<string>>} userId -> channelIds */
    this.byUser = new Map();
  }

  /**
   * Register a subscription. The returned channel is immediately eligible for
   * live publishes; the service then replays durable backlog through
   * `channel.offer`, which is cursor-deduplicated.
   */
  subscribe(userId, opts = {}) {
    if (!userId)
      throw new Error('SubscriptionHub.subscribe: userId is required');
    const userOnClose = opts.onClose;
    const channel = new Channel({
      ...opts,
      userId,
      onClose: (ch, reason) => {
        this._detach(ch);
        if (userOnClose) {
          try {
            userOnClose(ch, reason);
          } catch {
            /* user close hook failure is isolated */
          }
        }
      },
    });
    this.channels.set(channel.id, channel);
    if (!this.byUser.has(userId)) this.byUser.set(userId, new Set());
    this.byUser.get(userId).add(channel.id);
    return channel;
  }

  _detach(channel) {
    this.channels.delete(channel.id);
    const set = this.byUser.get(channel.userId);
    if (set) {
      set.delete(channel.id);
      if (set.size === 0) this.byUser.delete(channel.userId);
    }
  }

  /** Explicitly close + unregister a channel (client disconnect). */
  unsubscribe(channelOrId) {
    const channel =
      typeof channelOrId === 'string'
        ? this.channels.get(channelOrId)
        : channelOrId;
    if (channel) channel.close('unsubscribed');
    return Boolean(channel);
  }

  /**
   * Fan out one notification to all channels of its user. Closed channels are
   * pruned. Never throws for a dead transport — per-channel failures close the
   * channel and are counted.
   */
  publish(notification) {
    const stats = { delivered: 0, duplicate: 0, closed: 0, failed: 0 };
    const channelIds = this.byUser.get(notification.userId);
    if (!channelIds || channelIds.size === 0) return stats;

    for (const id of [...channelIds]) {
      const channel = this.channels.get(id);
      if (!channel) {
        stats.closed += 1;
        continue;
      }
      const outcome = channel.offer(notification);
      stats[outcome === 'closed' ? 'closed' : outcome] += 1;
    }
    return stats;
  }

  channelCount(userId) {
    const set = this.byUser.get(userId);
    return set ? set.size : 0;
  }

  totalChannels() {
    return this.channels.size;
  }

  closeAll(reason) {
    for (const channel of [...this.channels.values()])
      channel.close(reason || 'hub closed');
  }
}

/**
 * Outbox dispatcher. Reads the durable `notifications` table and pushes pending
 * rows through a publisher (default: the hub). A failing publisher records an
 * attempt and leaves the row pending, so a later `flush()` retries it.
 */
class NotificationDispatcher {
  constructor({ store, hub, publisher, logger } = {}) {
    this.store = store;
    this.hub = hub || null;
    this.publisher =
      typeof publisher === 'function'
        ? publisher
        : notification =>
            this.hub ? this.hub.publish(notification) : { delivered: 0 };
    this.logger = logger || { warn: noop, error: noop, log: noop };
  }

  flush() {
    const pending = this.store.listPendingNotifications();
    const summary = {
      scanned: pending.length,
      sent: 0,
      noSubscriber: 0,
      failed: 0,
    };
    for (const notification of pending) {
      let stats;
      try {
        stats = this.publisher(notification);
      } catch (error) {
        summary.failed += 1;
        this.store.recordNotificationAttempt(
          notification.id,
          error && error.message
        );
        if (this.logger && this.logger.warn) {
          this.logger.warn(
            'notification publish threw; kept pending for retry',
            {
              id: notification.id,
              error: error && error.message,
            }
          );
        }
        continue;
      }

      const delivered =
        typeof stats === 'number' ? stats : (stats && stats.delivered) || 0;
      // A `duplicate` result means a live channel's cursor already covers this
      // exact event (it was delivered live or replayed at resubscribe), so the
      // outbox row has fulfilled its push duty. The durable log still backs
      // future reconnect replays regardless of this state flag.
      const duplicates =
        typeof stats === 'number' ? 0 : (stats && stats.duplicate) || 0;
      if (delivered > 0 || duplicates > 0) {
        this.store.markNotificationSent(notification.id);
        summary.sent += 1;
      } else {
        // No live channel accepted it. It stays pending AND remains in the
        // durable log; a resubscribe replays it by cursor. We record an attempt
        // only for observability, not as a failure.
        this.store.recordNotificationAttempt(
          notification.id,
          'no-active-subscriber'
        );
        summary.noSubscriber += 1;
      }
    }
    return summary;
  }
}

module.exports = { Channel, SubscriptionHub, NotificationDispatcher };
