'use strict';

/**
 * Shared test helpers for the matchmaking suite.
 */

const fs = require('fs');
const os = require('os');
const path = require('path');
const {
  MatchmakingService,
  MemoryStore,
  SubscriptionHub,
} = require('../matchmaking');

/** Deterministic clock + id factory so test output/assertions are stable. */
function createHarness(options = {}) {
  let now = 1_700_000_000_000;
  let seq = 0;
  const nextId = prefix => `${prefix}_${String(++seq).padStart(6, '0')}`;
  const store = options.store || new MemoryStore();
  const hub = options.hub || new SubscriptionHub();
  const logs = [];
  const logger = {
    log: (...a) => logs.push(['log', ...a]),
    info: (...a) => logs.push(['info', ...a]),
    warn: (...a) => logs.push(['warn', ...a]),
    error: (...a) => logs.push(['error', ...a]),
    debug() {},
  };
  const service = new MatchmakingService({
    store,
    hub,
    logger,
    clock: () => now,
    ids: {
      queue: () => nextId('q'),
      game: () => nextId('game'),
      notification: () => nextId('evt'),
      attempt: () => nextId('att'),
    },
  });
  return {
    service,
    store,
    hub,
    logger,
    logs,
    now: () => now,
    advance(ms) {
      now += ms;
      return now;
    },
    async tick() {
      return service.tick();
    },
    /** Subscribe with a plain collecting channel (pull buffer + received list). */
    subscribe(userId, opts = {}) {
      return service.subscribe(userId, opts);
    },
    cleanup() {
      service.close();
    },
  };
}

function makeTempDir(prefix = 'gomoku-mm-test-') {
  return fs.mkdtempSync(path.join(os.tmpdir(), prefix));
}

function rimraf(dir) {
  try {
    fs.rmSync(dir, { recursive: true, force: true });
  } catch {
    // Windows occasionally holds a file briefly; tests don't depend on cleanup.
  }
}

/**
 * Minimal SSE-over-http client used by the end-to-end test. Parses complete
 * `id:` / `event:` / `data:` frames from the raw response stream.
 */
function openSse(port, userId, { lastEventId, pathPrefix = '' } = {}) {
  const http = require('http');
  const qs = new URLSearchParams({ userId });
  if (lastEventId) qs.set('lastEventId', lastEventId);
  const headers = {};
  if (lastEventId) headers['Last-Event-ID'] = lastEventId;
  const req = http.get(
    {
      host: '127.0.0.1',
      port,
      path: `${pathPrefix}/api/events?${qs.toString()}`,
      headers,
    },
    res => {
      sse.res = res;
      let buffer = '';
      res.setEncoding('utf8');
      res.on('data', chunk => {
        buffer += chunk;
        let separator;
        while ((separator = buffer.indexOf('\n\n')) !== -1) {
          const rawFrame = buffer.slice(0, separator);
          buffer = buffer.slice(separator + 2);
          const frame = parseFrame(rawFrame);
          if (frame && frame.event === 'matchCompleted') {
            sse.events.push(frame);
            for (const listener of sse.listeners) listener(frame);
          }
        }
      });
      res.on('error', error => sse.errors.push(error));
    }
  );
  req.on('error', error => sse.errors.push(error));

  const sse = {
    req,
    res: null,
    events: [],
    errors: [],
    listeners: [],
    onEvent(fn) {
      this.listeners.push(fn);
    },
    waitForEvent(timeoutMs = 2000, predicate = () => true) {
      return new Promise((resolve, reject) => {
        const existing = this.events.find(predicate);
        if (existing) return resolve(existing);
        const timer = setTimeout(() => {
          this.listeners.splice(this.listeners.indexOf(handler), 1);
          reject(
            new Error(
              `timed out waiting for SSE event (got ${this.events.length})`
            )
          );
        }, timeoutMs);
        const handler = frame => {
          if (predicate(frame)) {
            clearTimeout(timer);
            resolve(frame);
          }
        };
        this.listeners.push(handler);
      });
    },
    close() {
      try {
        req.destroy();
      } catch {
        /* noop */
      }
    },
  };
  return sse;
}

function parseFrame(rawFrame) {
  let id = null;
  let event = 'message';
  const dataLines = [];
  for (const line of rawFrame.split('\n')) {
    if (line.startsWith('id:')) id = line.slice(3).trim();
    else if (line.startsWith('event:')) event = line.slice(6).trim();
    else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
    else if (line.startsWith(':')) {
      /* comment / heartbeat */
    }
  }
  if (dataLines.length === 0) return null;
  try {
    return { id, event, data: JSON.parse(dataLines.join('\n')) };
  } catch {
    return null;
  }
}

function postJSON(port, urlPath, body) {
  const http = require('http');
  const payload = JSON.stringify(body || {});
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        host: '127.0.0.1',
        port,
        path: urlPath,
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'Content-Length': Buffer.byteLength(payload),
        },
      },
      res => {
        let raw = '';
        res.setEncoding('utf8');
        res.on('data', c => (raw += c));
        res.on('end', () => {
          try {
            resolve({ status: res.statusCode, body: JSON.parse(raw) });
          } catch {
            resolve({ status: res.statusCode, body: raw });
          }
        });
      }
    );
    req.on('error', reject);
    req.write(payload);
    req.end();
  });
}

function getJSON(port, urlPath) {
  const http = require('http');
  return new Promise((resolve, reject) => {
    http
      .get({ host: '127.0.0.1', port, path: urlPath }, res => {
        let raw = '';
        res.setEncoding('utf8');
        res.on('data', c => (raw += c));
        res.on('end', () => {
          try {
            resolve({ status: res.statusCode, body: JSON.parse(raw) });
          } catch {
            resolve({ status: res.statusCode, body: raw });
          }
        });
      })
      .on('error', reject);
  });
}

const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

module.exports = {
  createHarness,
  makeTempDir,
  rimraf,
  openSse,
  parseFrame,
  postJSON,
  getJSON,
  sleep,
};
