'use strict';

/**
 * Transport adapter: attach the reliable MatchmakingService to an existing
 * socket.io server (the repo's `server.ts` already creates `io`).
 *
 * Wire protocol (socket.io v2-compatible):
 *   client -> server:  'matchmaking:enqueue'   { userId, queueId?, displayName? }, ack
 *   client -> server:  'matchmaking:cancel'    { userId, queueId? }, ack
 *   client -> server:  'matchmaking:subscribe' { userId, lastEventId? }, ack
 *   server -> client:  'matchCompleted'        { id, userSeq, gameId, status, opponentUserId, ... }
 *   client -> server:  'matchmaking:unsubscribe'
 *   socket disconnect -> channel closed (no further emits to the dead socket)
 *
 * The adapter only translates between socket.io and the service's Channel
 * sink; all consistency guarantees live in the service/store/hub.
 */

const { MATCH_EVENT_TYPE } = require('./service');
const { ValidationError } = require('./store');

function wireEvent(notification) {
  return {
    id: notification.id,
    seq: notification.seq,
    userSeq: notification.userSeq,
    type: notification.type || MATCH_EVENT_TYPE,
    gameId: notification.gameId,
    ...notification.payload,
  };
}

function attachMatchmaking(io, service, options = {}) {
  const logger = options.logger || {
    warn() {},
    error() {},
    log() {},
    info() {},
  };

  io.on('connection', socket => {
    /** @type {import('./hub').Channel | null} */
    let channel = null;

    const closeChannel = reason => {
      if (channel) {
        channel.close(reason);
        channel = null;
      }
    };

    socket.on('matchmaking:enqueue', (data, ack) => {
      try {
        const result = service.enqueue(data || {});
        if (typeof ack === 'function') ack({ ok: true, ...result });
      } catch (error) {
        logger.warn('matchmaking:enqueue rejected', {
          error: error && error.message,
        });
        if (typeof ack === 'function') {
          ack({
            ok: false,
            code: (error && error.code) || 'ERROR',
            message: error && error.message,
          });
        }
      }
    });

    socket.on('matchmaking:cancel', (data, ack) => {
      try {
        const result = service.cancel(data || {});
        if (typeof ack === 'function') ack({ ok: true, ...result });
      } catch (error) {
        if (typeof ack === 'function') {
          ack({
            ok: false,
            code: (error && error.code) || 'ERROR',
            message: error && error.message,
          });
        }
      }
    });

    socket.on('matchmaking:subscribe', (data, ack) => {
      try {
        const userId = data && data.userId;
        if (!userId) throw new ValidationError('subscribe requires userId');
        closeChannel('replaced by a new subscription');

        channel = service.subscribe(userId, {
          lastEventId: data.lastEventId,
          send: notification => {
            // Never write to a socket that has disconnected. The disconnect
            // handler also closes the channel; this is the last-line guard.
            if (!socket.connected) return false;
            socket.emit(MATCH_EVENT_TYPE, wireEvent(notification));
            return true;
          },
        });

        if (typeof ack === 'function') {
          ack({ ok: true, channelId: channel.id, cursor: channel.cursor });
        }
      } catch (error) {
        logger.warn('matchmaking:subscribe failed', {
          error: error && error.message,
        });
        if (typeof ack === 'function') {
          ack({
            ok: false,
            code: (error && error.code) || 'ERROR',
            message: error && error.message,
          });
        }
      }
    });

    socket.on('matchmaking:unsubscribe', () =>
      closeChannel('client unsubscribe')
    );
    socket.on('disconnect', () => closeChannel('socket disconnected'));
  });

  return io;
}

module.exports = { attachMatchmaking, wireEvent, MATCH_EVENT_TYPE };
