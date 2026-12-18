// Compare product code from two immutable Git revisions with one test harness.
// Requires a disposable TEST_DATABASE_URL, Go, Node, Git and tar. No service URL.
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { tmpdir } from 'node:os';

const repo = fileURLToPath(new URL('../', import.meta.url));
const [base, candidate, count = '20'] = process.argv.slice(2);
const trials = Number(count);
if (!base || !candidate || !Number.isInteger(trials) || trials < 1 || trials > 100) {
  throw new Error('Usage: node scripts/measure-recovery.mjs BASE_SHA NEW_SHA [trials per scenario, 1-100]');
}
if (!process.env.TEST_DATABASE_URL) throw new Error('Set TEST_DATABASE_URL to a disposable local PostgreSQL URL');

function git(...args) {
  return execFileSync('git', args, { cwd: repo, encoding: 'utf8' }).trim();
}

function summarize(rows) {
  const times = rows.filter(r => r.copies > 0).map(r => r.recovery_us).sort((a, b) => a - b);
  const down = rows.map(r => r.downtime_us);
  const percentile = p => times[Math.ceil(times.length * p) - 1] ?? null;
  return {
    trials: rows.length,
    missing: rows.filter(r => !r.copies).length,
    duplicates: rows.reduce((total, r) => total + Math.max(0, r.copies - 1), 0),
    min_downtime_us: Math.min(...down),
    max_downtime_us: Math.max(...down),
    median_us: percentile(0.5),
    p95_us: percentile(0.95),
  };
}

function measure(revision) {
  const sha = git('rev-parse', '--verify', '--end-of-options', revision + '^{commit}');
  const dir = mkdtempSync(join(tmpdir(), 'splitter-measure-'));
  try {
    const archive = join(dir, 'revision.tar');
    git('archive', '--format=tar', '--output=' + archive, sha);
    execFileSync('tar', ['-xf', archive, '-C', dir]);
    // Both runs use the same explicit retry batch. The earlier revision did
    // not yet have the web scheduler, which this harness never invokes.
    for (const name of ['roundtrip_test.go', 'recovery_test.go']) {
      const path = join('tests', 'peers', name);
      const code = readFileSync(join(repo, path), 'utf8').replaceAll('\r\n','\n')
        .replace('federation.StartPublicDelivery(ctx)', 'panic("expected manual delivery")');
      writeFileSync(join(dir, path), code);
    }
    const rows = [];
    for (let i = 0; i < trials; i += 4) {
      const n = Math.min(4, trials - i);
      const output = execFileSync('go', ['test', '-count=1', '-v', '-run', '^TestReplyRecovery$', './tests/peers'], {
        cwd: dir, encoding: 'utf8', maxBuffer: 8 * 1024 * 1024,
        env: { ...process.env, PEER_TRIALS: String(n), PEER_OBSERVE: '1', GOWORK: 'off' },
      });
      const results = Array.from(output.matchAll(/TRIAL (\{.*\})/g), m => JSON.parse(m[1]));
      if (results.length !== 3 * n) throw new Error('Unexpected number of observations. Check the test database.');
      for (const row of results) {
        if (!row.copies) row.recovery_us = null;
        // In the lost ACK case the reply was already visible before recovery.
        if (row.scenario === 'drop-ack') {
          row.replay_us = row.recovery_us;
          delete row.recovery_us;
        }
        rows.push(row);
      }
      console.error(sha.slice(0, 10), rows.length / 3, 'of', trials, 'per scenario');
    }
    return {
      sha,
      offline: summarize(rows.filter(r => r.scenario === 'offline')),
      commit_crash: summarize(rows.filter(r => r.scenario === 'commit-crash')),
      acknowledged_after_retry: rows.filter(r => r.scenario === 'drop-ack' && r.copies === 1).length,
      rows,
    };
  } finally {
    rmSync(dir, { recursive: true, force: true, maxRetries: 3 });
  }
}
const results = [measure(base), measure(candidate)];
console.log(JSON.stringify(results, null, 2));
