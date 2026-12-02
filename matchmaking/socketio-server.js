'use strict';

/**
 * Reference entry: run the reliable matchmaking service over socket.io v2
 * (the same transport the existing Gomoku client uses).
 *
 *   npm install            # installs socket.io (already in package.json)
 *   node matchmaking/socketio-server.js
 *   PORT=5051 DATA_DIR=./.mm-data node matchmaking/socketio-server.js
 *
 * The matching loop runs on TICK_INTERVAL_MS (default 500ms; set 0 to drive
 * via the `matchmaking:tick` socket event / your own scheduler).
 *
 * Client events (see matchmaking/socketio-adapter.js):
 *   emit 'matchmaking:enqueue'   { userId, queueId?, displayName? }  -> ack
 *   emit 'matchmaking:subscribe' { userId, lastEventId? }            -> ack
 *   on   'matchCompleted'        { id, userSeq, gameId, status, ... }
 *
 * The HTTP+SSE server (matchmaking/http-server.js) is the dependency-free
 * reference used by `npm test` and `npm run match:e2e`.
 */

const http = require('http');
const { MatchmakingService, MemoryStore, PersistentStore } = require('./index');
const { attachMatchmaking } = require('./socketio-adapter');

function main() {
  let socketIo;
  try {
    // eslint-disable-next-line global-require
    socketIo = require('socket.io');
  } catch (error) {
    console.error(
      '[matchmaking:socketio] 缺少 socket.io 依赖。请先在仓库根目录执行 `npm install`（或 yarn install）。'
    );
    console.error(
      '核心匹配流程与 HTTP/SSE 验证不依赖 socket.io：`npm test`、`npm run match:demo`、`npm run match:e2e`。'
    );
    process.exit(2);
  }

  const logger = {
    log: (...a) => console.log('[matchmaking]', ...a),
    info: (...a) => console.log('[matchmaking]', ...a),
    warn: (...a) => console.warn('[matchmaking:warn]', ...a),
    error: (...a) => console.error('[matchmaking:error]', ...a),
  };

  const dataDir = process.env.DATA_DIR || null;
  const store = dataDir ? new PersistentStore(dataDir) : new MemoryStore();
  if (dataDir) logger.log(`persistent store: ${dataDir}`);

  const service = new MatchmakingService({ store, logger });

  const httpServer = http.createServer((req, res) => {
    if (req.url === '/health') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ ok: true, transport: 'socket.io' }));
      return;
    }
    res.writeHead(404);
    res.end();
  });

  const io = socketIo(httpServer, {
    // socket.io v2 ignores unknown options gracefully; origins are unrestricted
    // for local verification. Lock this down in production.
    serveClient: false,
  });

  attachMatchmaking(io, service, { logger });

  // Optional manual trigger over the socket as well.
  io.on('connection', socket => {
    socket.on('matchmaking:tick', async (_data, ack) => {
      try {
        const result = await service.tick();
        if (typeof ack === 'function') ack({ ok: true, ...result });
      } catch (error) {
        if (typeof ack === 'function')
          ack({ ok: false, message: error.message });
      }
    });
  });

  const port = Number(process.env.PORT || 5051);
  httpServer.listen(port, process.env.HOST || '0.0.0.0', () => {
    logger.log(`socket.io matchmaking server listening on http://${port}`);
    const intervalMs = Number(process.env.TICK_INTERVAL_MS || 500);
    if (intervalMs > 0) service.start({ intervalMs });
    else service.recover();
  });

  const shutdown = signal => {
    logger.log(`received ${signal}, shutting down`);
    service.close();
    io.close();
    httpServer.close(() => process.exit(0));
    setTimeout(() => process.exit(0), 1000).unref();
  };
  process.on('SIGINT', () => shutdown('SIGINT'));
  process.on('SIGTERM', () => shutdown('SIGTERM'));
}

main();
