// Run after an application image build: node .github/scripts/test-image-contracts.mjs IMAGE
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';

const image = process.argv[2];
if (!image) throw new Error('Pass the built Treckrr image name');
const docker = (args, options = {}) => execFileSync('docker', args, { encoding: 'utf8', ...options });

// Export a synthetic context so Docker itself evaluates the repository's ignore rules.
const scratch = mkdtempSync(path.join(tmpdir(), 'treckrr-image-test-'));
try {
  const source = path.join(scratch, 'source');
  const output = path.join(scratch, 'export');
  mkdirSync(source);
  copyFileSync(new URL('../../.dockerignore', import.meta.url), path.join(source, '.dockerignore'));
  const samples = ['audit-results/private.json', '.env.staging', 'internal/.env.secret', 'cmd/app/main.go', 'internal/web/static/asset.js', 'go.mod'];
  for (const sample of samples) {
    mkdirSync(path.dirname(path.join(source, sample)), { recursive: true });
    writeFileSync(path.join(source, sample), 'fixture');
  }
  docker(['build', '-f', '-', '--output', 'type=local,dest=' + output, source], { input: 'FROM scratch\nCOPY . /\n' });
  for (const sample of samples.slice(0, 3)) assert.equal(existsSync(path.join(output, sample)), false, sample);
  for (const sample of samples.slice(3)) assert.ok(existsSync(path.join(output, sample)), sample);
} finally {
  rmSync(scratch, { recursive: true, force: true });
}

const probe = JSON.parse(docker(['image', 'inspect', '--format', '{{json .Config.Healthcheck.Test}}', image]));
assert.equal(probe[0], 'CMD-SHELL');
const listener = String.raw`
set -eu
cat > /tmp/health-reply <<'SH'
#!/bin/sh
read -r request
case "$request" in "GET /healthz "*) ;; *) exit 1 ;; esac
printf 'HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\nok'
SH
chmod +x /tmp/health-reply
nc -lk -s 127.0.0.1 -p "$1" -e /tmp/health-reply &
pid=$!
for i in 1 2 3 4 5; do
  if sh -c "$2"; then break; fi
  sleep 1
done
sh -c "$2"
kill "$pid"
wait "$pid" || true
if sh -c "$2"; then exit 1; fi
`;
for (const port of ['8080', '8181']) {
  const env = port === '8080' ? [] : ['-e', 'APP_PORT=' + port];
  docker(['run', '--rm', '--network', 'none', ...env, '--entrypoint', 'sh', image, '-c', listener, 'health-test', port, probe[1]]);
}
// Fixed versions for the Alpine 3.24 package issues reported in the December audit.
docker(['run', '--rm', '--network', 'none', '--entrypoint', 'apk', image, 'info', '-e', 'busybox>=1.37.0-r32', 'libssl3>=3.5.10-r0', 'libcrypto3>=3.5.10-r0']);
console.log('Build context, health ports and application image package checks passed.');
