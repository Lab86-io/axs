#!/usr/bin/env node
// Starts the access program for this system, which npm installed next to this package.
'use strict';
const { spawn } = require('child_process');
const { existsSync } = require('fs');
const { join } = require('path');

const system = { darwin: 'darwin', linux: 'linux', win32: 'windows' }[process.platform];
const chip = { arm64: 'arm64', x64: 'amd64' }[process.arch];
const name = `access-shell-${system}-${chip}`;
// The GitHub release tarball includes the programs. Registry installs
// use one platform-specific optional dependency.
const suffix = system === 'windows' ? '.exe' : '';
let program = join(__dirname, 'bin', `access-${system}-${chip}${suffix}`);
try {
  if (!existsSync(program)) program = require.resolve(`${name}/bin/access${suffix}`);
} catch {
  console.error(system && chip
    ? `access: the package ${name} is missing. Install access-shell again, with optional dependencies.`
    : `access: there is no build for ${process.platform} ${process.arch}`);
  process.exit(255);
}
const args = process.argv.slice(2);
if (process.execve && system !== 'windows') {
  process.execve(program, [program, ...args]); // becomes access, and does not return
}
const child = spawn(program, args, { stdio: 'inherit' });
// The terminal sends these to both. access decides what they mean.
for (const s of ['SIGINT', 'SIGQUIT', 'SIGBREAK']) try { process.on(s, () => {}); } catch {}
for (const s of ['SIGTERM', 'SIGHUP']) process.on(s, () => child.kill(s));
child.on('error', (e) => { console.error(`access: ${e.message}`); process.exit(255); });
child.on('exit', (code, signal) => {
  if (signal) { process.removeAllListeners(signal); process.kill(process.pid, signal); } else process.exit(code);
});
