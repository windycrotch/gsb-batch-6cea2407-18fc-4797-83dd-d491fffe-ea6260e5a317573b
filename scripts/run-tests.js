'use strict';

/**
 * Cross-platform test entry point: enumerates every `*.test.js` in `../test`
 * and runs them with the built-in node:test runner. Zero external
 * dependencies; works on Node 18+ (verified on Node 20 and Node 24).
 *
 *   node scripts/run-tests.js
 *   npm test
 *
 * Kept outside `test/` so a bare `node --test` discovery does not load this
 * runner as a test file (which would recursively spawn the suite).
 */

const { spawnSync } = require('child_process');
const fs = require('fs');
const path = require('path');

const repoRoot = path.join(__dirname, '..');
const testDir = path.join(repoRoot, 'test');
const files = fs
  .readdirSync(testDir)
  .filter(name => name.endsWith('.test.js'))
  .map(name => path.join(testDir, name))
  .sort();

if (files.length === 0) {
  console.error('No *.test.js files found in', testDir);
  process.exit(1);
}

const args = ['--test', ...files, ...process.argv.slice(2)];
const result = spawnSync(process.execPath, args, {
  stdio: 'inherit',
  cwd: repoRoot,
});

if (result.error) {
  console.error('Failed to spawn test runner:', result.error);
  process.exit(1);
}
process.exit(result.status === null ? 1 : result.status);
