'use strict';

/**
 * Zero-dependency HTTP + Server-Sent Events transport for the matchmaking
 * service. This is the runnable, locally verifiable server:
 *
 *   node matchmaking/http-server.js                # in-memory, port 5050
 *   DATA_DIR=./.mm-data PORT=5050 node ...          # persistent (restart recovery)
 *   TICK_INTERVAL_MS=0 node ...                    # manual POST /api/tick only
 *
 * Endpoints:
 *   GET  /                       manual verification page (public/index.html)
 *   GET  /api/health
 *   POST /api/enqueue            { userId, queueId?, displayName? }  (idempotent)
 *   POST /api/cancel             { userId, queueId? }
 *   POST /api/tick               run one pairing round -> { matched, errors }
 *   POST /api/recover            startup reconciliation
 *   GET  /api/state              queue/games/notifications snapshot
 *   GET  /api/events?userId=...  SSE stream; honors `Last-Event-ID` header
 *                                or `?lastEventId=` for replay-on-resubscribe
 */

const http = require('http');
const fs = require('fs');
const path = require('path');
const { MatchmakingService, MemoryStore, PersistentStore } = require('./index');

const PUBLIC_DIR = path.join(__dirname, 'public');
const HEARTBEAT_MS = 15000;
const MAX_BODY_BYTES = 1024 * 1024;

const defaultLogger = {
  log: (...args) => console.log('[matchmaking]', ...args),
  info: (...args) => console.log('[matchmaking]', ...args),
  warn: (...args) => console.warn('[matchmaking:warn]', ...args),
  error: (...args) => console.error('[matchmaking:error]', ...args),
};

function sendJSON(res, statusCode, body) {
  const payload = JSON.stringify(body);
  res.writeHead(statusCode, {
    'Content-Type': 'application/json; charset=utf-8',
    'Content-Length': Buffer.byteLength(payload),
    'Cache-Control': 'no-store',
  });
  res.end(payload);
}

function readJSONBody(req) {
  return new Promise((resolve, reject) => {
    let size = 0;
    const chunks = [];
    req.on('data', chunk => {
      size += chunk.length;
      if (size > MAX_BODY_BYTES) {
        reject(new Error('request body too large'));
        req.destroy();
        return;
      }
      chunks.push(chunk);
    });
    req.on('end', () => {
      if (chunks.length === 0) return resolve({});
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString('utf8')));
      } catch (error) {
        reject(error);
      }
    });
    req.on('error', reject);
  });
}

function sseFrame(notification) {
  const data = {
    id: notification.id,
    seq: notification.seq,
    userSeq: notification.userSeq,
    type: notification.type,
    gameId: notification.gameId,
    ...notification.payload,
  };
  return [
    `id: ${notification.id}`,
    `event: ${notification.type || 'matchCompleted'}`,
    `data: ${JSON.stringify(data)}`,
    '',
    '',
  ].join('\n');
}

/**
 * Create an HTTP server bound to a MatchmakingService. Exported for tests and
 * for the end-to-end sample (they listen on port 0).
 */
function createMatchmakingHttpServer(options = {}) {
  const service =
    options.service || new MatchmakingService({ logger: options.logger });
  const logger = options.logger || defaultLogger;

  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://localhost');
    const pathname = url.pathname;

    try {
      if (
        req.method === 'GET' &&
        (pathname === '/' || pathname === '/index.html')
      ) {
        const indexFile = path.join(PUBLIC_DIR, 'index.html');
        fs.readFile(indexFile, (error, content) => {
          if (error) {
            sendJSON(res, 404, { ok: false, error: 'index page missing' });
            return;
          }
          res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
          res.end(content);
        });
        return;
      }

      if (req.method === 'GET' && pathname === '/api/health') {
        sendJSON(res, 200, { ok: true, time: Date.now() });
        return;
      }

      if (req.method === 'GET' && pathname === '/api/state') {
        sendJSON(res, 200, { ok: true, state: service.snapshot() });
        return;
      }

      if (req.method === 'POST' && pathname === '/api/enqueue') {
        const body = await readJSONBody(req);
        const result = service.enqueue(body);
        sendJSON(res, 200, { ok: true, ...result });
        return;
      }

      if (req.method === 'POST' && pathname === '/api/cancel') {
        const body = await readJSONBody(req);
        sendJSON(res, 200, { ok: true, ...service.cancel(body) });
        return;
      }

      if (req.method === 'POST' && pathname === '/api/tick') {
        await readJSONBody(req).catch(() => ({}));
        const result = await service.tick();
        sendJSON(res, 200, { ok: true, ...result });
        return;
      }

      if (req.method === 'POST' && pathname === '/api/recover') {
        await readJSONBody(req).catch(() => ({}));
        sendJSON(res, 200, { ok: true, recovery: service.recover() });
        return;
      }

      if (req.method === 'GET' && pathname === '/api/events') {
        const userId = url.searchParams.get('userId');
        if (!userId) {
          sendJSON(res, 400, {
            ok: false,
            error: 'userId query parameter is required',
          });
          return;
        }
        const lastEventId =
          req.headers['last-event-id'] ||
          url.searchParams.get('lastEventId') ||
          undefined;

        res.writeHead(200, {
          'Content-Type': 'text/event-stream; charset=utf-8',
          'Cache-Control': 'no-cache, no-transform',
          'Connection': 'keep-alive',
          'X-Accel-Buffering': 'no',
        });
        // Flush headers / establish the stream before any replay writes.
        res.write(': connected\n\n');

        let closed = false;
        const writeFrame = notification => {
          if (closed || res.writableEnded || res.destroyed) return false;
          try {
            const ok = res.write(sseFrame(notification));
            return ok !== false;
          } catch (error) {
            logger.warn('SSE write failed; closing subscription', {
              error: error.message,
            });
            return false;
          }
        };

        const channel = service.subscribe(userId, {
          lastEventId,
          send: writeFrame,
          onClose: () => {
            // Channel closed (e.g. sink failure) — make sure the socket side tears down.
            if (!closed) {
              closed = true;
              clearInterval(heartbeat);
              try {
                res.end();
              } catch {
                /* already gone */
              }
            }
          },
        });

        const heartbeat = setInterval(() => {
          if (closed || res.writableEnded || res.destroyed) {
            clearInterval(heartbeat);
            return;
          }
          try {
            res.write(': heartbeat\n\n');
          } catch {
            /* write error will close via request close */
          }
        }, HEARTBEAT_MS);
        if (typeof heartbeat.unref === 'function') heartbeat.unref();

        const teardown = () => {
          if (closed) return;
          closed = true;
          clearInterval(heartbeat);
          channel.close('client disconnected');
        };
        req.on('close', teardown);
        req.on('aborted', teardown);
        res.on('close', teardown);
        return;
      }

      sendJSON(res, 404, {
        ok: false,
        error: `not found: ${req.method} ${pathname}`,
      });
    } catch (error) {
      const status = error && error.code === 'VALIDATION_ERROR' ? 400 : 500;
      if (!res.headersSent) {
        sendJSON(res, status, { ok: false, error: error && error.message });
      } else {
        try {
          res.end();
        } catch {
          /* noop */
        }
      }
      if (status === 500)
        logger.error('http handler error', { error: error && error.stack });
    }
  });

  server.matchmakingService = service;
  return { server, service };
}

/** Build a service + server from environment-ish options and listen. */
function startMatchmakingServer(options = {}) {
  const logger = options.logger || defaultLogger;
  let store;
  if (options.dataDir || process.env.DATA_DIR) {
    const dataDir = options.dataDir || process.env.DATA_DIR;
    store = new PersistentStore(dataDir);
    logger.log(`using persistent store at ${dataDir}`);
  } else {
    store = new MemoryStore();
  }
  const service = new MatchmakingService({ store, logger });
  const { server } = createMatchmakingHttpServer({ service, logger });

  const port =
    options.port !== undefined && options.port !== null
      ? Number(options.port)
      : Number(process.env.PORT || 5050);
  const host = options.host || process.env.HOST || '0.0.0.0';
  server.listen(port, host, () => {
    logger.log(`matchmaking server listening on http://${host}:${port}`);
    const intervalMs =
      options.tickIntervalMs !== undefined
        ? options.tickIntervalMs
        : Number(process.env.TICK_INTERVAL_MS || 500);
    if (intervalMs > 0) {
      service.start({ intervalMs });
    } else {
      service.recover();
      logger.log('auto tick disabled (TICK_INTERVAL_MS=0); use POST /api/tick');
    }
  });

  const shutdown = signal => {
    logger.log(`received ${signal}; shutting down`);
    service.close();
    server.close(() => process.exit(0));
    setTimeout(() => process.exit(0), 1000).unref();
  };
  process.on('SIGINT', () => shutdown('SIGINT'));
  process.on('SIGTERM', () => shutdown('SIGTERM'));

  return { server, service };
}

if (require.main === module) {
  startMatchmakingServer();
}

module.exports = {
  createMatchmakingHttpServer,
  startMatchmakingServer,
  sseFrame,
};
