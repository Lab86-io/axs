#!/usr/bin/env node
// Starts the axs program for this system, which npm installed next to this package.
'use strict';
const { spawn } = require('child_process');

const system = { darwin: 'darwin', linux: 'linux', win32: 'windows' }[process.platform];
const chip = { arm64: 'arm64', x64: 'amd64' }[process.arch];
const name = `axs-shell-${system}-${chip}`;
let program;
try {
  program = require.resolve(`${name}/bin/axs${system === 'windows' ? '.exe' : ''}`);
} catch {
  console.error(system && chip
    ? `axs: the package ${name} is missing. Install axs-shell again, with optional dependencies.`
    : `axs: there is no build for ${process.platform} ${process.arch}`);
  process.exit(255);
}
const args = process.argv.slice(2);
if (process.execve && system !== 'windows') {
  process.execve(program, [program, ...args]); // becomes axs, and does not return
}
const child = spawn(program, args, { stdio: 'inherit' });
// The terminal sends these to both. axs decides what they mean.
for (const s of ['SIGINT', 'SIGQUIT', 'SIGBREAK']) try { process.on(s, () => {}); } catch {}
for (const s of ['SIGTERM', 'SIGHUP']) process.on(s, () => child.kill(s));
child.on('error', (e) => { console.error(`axs: ${e.message}`); process.exit(255); });
child.on('exit', (code, signal) => {
  if (signal) { process.removeAllListeners(signal); process.kill(process.pid, signal); } else process.exit(code);
});
