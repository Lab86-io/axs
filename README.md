# Access

Your shell should outlive your Wi-Fi.

Access is a remote shell for people and agents. What you type appears at once, and what you started keeps running when the connection drops. One file is the client, the server and an MCP bridge, for Linux, macOS and Windows.

![ssh and access on the same bad connection, which disappears for six seconds](site/demo.gif)

This is a recording of both programs on one emulated link: about 120 ms there and back, 5% of packets lost, and no network from second 10 to second 16. Access is back 0.34 s after the network, and ssh 4.9 s after it. We made nine recordings with version 0.2.0 and kept the one where ssh took its median time. You can [make your own](#measurements).

> **This is a prototype, and nobody outside the project has audited it.** The encryption is standard TLS 1.3 and QUIC, but everything around it is new. Keep ssh next to it, and do not use it yet for machines that matter most.

## Moving from axs

Access is the new name of axs. This branch is a development build. The published v0.5.2 assets still use the original name. To try this branch without replacing an installed program, run `go build -o ./bin/access ./cmd/access` and `./bin/access version`. The installation commands below describe the Access release layout.

- The executable is `access`. The Rust package is `access-client`, imported as `access_client`. Update MCP configuration to run `access mcp` and refresh the tools list. The new tool prefix is `access_`. Cached `axs_*` calls still work.
- Access reads `ACCESS_HOME`, then legacy `AXS_HOME`. With neither configured, both clients reuse an existing `~/.axs` for keys, saved hosts and state. Fresh installations use `~/.access`. Keep the original directory in place and keep any custom service environment. New addresses use `access://`. Existing `axs://` pins and version 0 protocol identifiers stay valid.
- Existing service names are reused during service management. Keep the old binary available for legacy service definitions, SSH aliases and saved transports until those references have been updated. Check jobs and open terminals before restarting anything.
- To try a separate identity without changing existing access, set `ACCESS_HOME` to a new private directory. Run `access skill --install` after installing the new CLI. It preserves custom edits. Old skill directories can be retired once the old client is no longer used.

## Install

| | |
|---|---|
| Homebrew, on macOS and Linux | `brew install lab86-io/tap/access` |
| Any Linux or Mac, without root | `curl -fsSL https://github.com/Lab86-io/access/releases/latest/download/install.sh \| sh` |
| Windows, in PowerShell | `irm https://github.com/Lab86-io/access/releases/latest/download/install.ps1 \| iex` |
| Scoop | `scoop install https://lab86-io.github.io/access/scoop/access.json` |
| mise | `mise use -g github:Lab86-io/access` |
| Nix | `nix profile install github:Lab86-io/access` |
| Go | `go install github.com/Lab86-io/access/cmd/access@latest` |
| Docker | `docker run --rm -it -v ~/.access:/root/.access ghcr.io/lab86-io/access find` |

Debian and Ubuntu:

```sh
sudo curl -fsSLo /etc/apt/sources.list.d/access.sources https://lab86-io.github.io/access/apt/access.sources
sudo apt update && sudo apt install access
```

Fedora, RHEL and their relatives (on openSUSE, the folder is `/etc/zypp/repos.d` and the command is `zypper`):

```sh
sudo curl -fsSLo /etc/yum.repos.d/access.repo https://lab86-io.github.io/access/rpm/access.repo
sudo dnf install access
```

[The latest release](https://github.com/Lab86-io/access/releases/latest) also has packages for Alpine and Arch and the bare programs. `gh attestation verify FILE --repo Lab86-io/access` proves that a file was built from this source.

## Connect two machines

On the machine that you want to reach:

```sh
access pair                  # starts the server and shows a code, such as K7QM-2XPD
```

On the one you sit at:

```sh
access pair K7QM-2XPD        # finds the machine, and from then on
access robot                 # opens a terminal on it
```

That is all. There are no keys to copy and no unknown key to accept, because the code proves both sides to each other. It works once, for ten minutes, and it finds machines on the same network or tailnet. For others there is [a relay](#from-anywhere).

To give somebody less than everything, say so when you make the code:

```sh
access pair --ttl 8h --path /srv/app --op fs.read
```

If you can already reach the machine with ssh, one command does both sides:

```sh
access up you@robot
```

It copies the program over ssh, starts it as a user service without root, and exchanges keys inside the ssh connection. If port 7422 is closed, access travels inside ssh instead. You do not have to remember this command: `access you@robot` offers to do it when it does not know the machine yet.

## From anywhere

`access pair` needs both machines on the same network or tailnet. To reach a machine behind a router without opening a port, run a **relay** on any machine with a public address, such as a small cloud server:

```sh
access relay serve --name relay.example.com    # shows the address of the relay, access://…@relay.example.com:443
```

On the machine that you want to reach:

```sh
access relay on access://…@relay.example.com:443
access pair                                    # shows a line that works from any network
```

- The machine connects out to the relay, which knows it by its public key. The relay introduces the other side, and passes the packets of both on. It cannot read them, change them, or pose as either side, because your connection runs inside, encrypted from end to end.
- Meanwhile both look for a direct way past the relay. Two ordinary home routers allow one, and then the relay is out of the picture. Some office and phone networks do not. `access info robot` says which way a connection takes.
- At home or on your tailnet, access connects directly and does not ask the relay.
- The relay learns the public keys of machines, network addresses, and when and how much is sent. Anyone who knows its address can use it, so it limits how much it passes on: `--rate` for one connection, `--total` for all.

`access relay` says whether a machine can be reached this way, and `access relay off` ends it. The relay needs port 443 for UDP and TCP, or another one that you choose with `--listen`. On Linux, 443 needs root, or the systemd unit in [packaging/relay](https://github.com/Lab86-io/access/tree/main/packaging/relay), which gives the relay that port and little else. The project does not run a relay for everybody, and access never uses one that you did not name.

## Tailscale

Run this on each of your machines:

```sh
access service install --tailnet
```

Now `access robot` works from every other machine of yours, by the name it has in Tailscale. There is nothing to copy and no key to accept.

- The server listens on the Tailscale address only, so nobody on the internet or your local network can reach it.
- `--tailnet` lets in devices that belong to your own Tailscale account. Shared devices, tagged devices and other people on the tailnet stay out. To let in one device only, use `access authorize tailnet:laptop`.
- Tailscale says which device is asking. The server then calls that device back and checks its key, so a container or a network behind it cannot get in under its name. **Any user on that device can**, so think twice if you share a computer.
- `access authorize` lists who got in. `access revoke laptop` throws a device out and keeps it out.

`access up you@robot --tailnet` does the same over ssh.

## Find a machine

```sh
access                  # type a few letters, press Enter, and you are on the machine
access find             # the same list as text, or as JSON with --json
```

The last list appears at once, and the new one usually takes about half a second.

The list has your saved machines, your tailnet and the local network. It says which ones are ready, which run access but do not let you in, and which have no access yet. For those last ones, the search offers to set it up.

On a local network without Tailscale nothing proves who answers. access shows such a machine as `new`, and connects after you have [paired](#connect-two-machines) with it.

## Terminals

```sh
access robot                    # open one. Closing the window leaves it running
access attach robot             # come back to it, from any machine with your key
access robot htop               # run one program
```

- If the network disappears, keep typing. Every key arrives exactly once when it returns.
- Lines that scroll away land in your own terminal's scrollback.
- Ctrl-V with an image on the clipboard copies it to the machine and types its path. Dragging a file into the window does the same.
- `access show report.html`, run on the machine, asks to open that file or link on yours.
- Enter, then `~.` leaves. Enter, then `~?` lists the other keys.

`access ui` shows all your machines and terminals in a browser. `access ui --listen 100.x.y.z --qr` does so on your phone, over a private network such as Tailscale.

## Ask the agent on a machine

If Claude Code, Codex, Gemini, Cursor or OpenCode is installed there, give it a prompt from here:

```sh
access robot -p "why is the disk full?"              # prints the answer
access ask robot "make the tests pass"               # opens the agent, and you watch and answer
journalctl -u app | access ask robot -p "what broke?"
access ask web1,web2,web3 -p "is anything wrong here?"
```

- `--with codex` chooses one. Otherwise access takes the first that is installed. `ACCESS_AGENT` sets your favorite.
- `--cwd DIR` is where it works. Everything after `--` goes to the agent, such as `-- --model opus`. An agent asks before it does something risky, or refuses if nobody is there to ask. access does not change that.
- If the machine has no agent, or with `--here`, the agent on your own machine does the work there through access.

Like every terminal, it keeps running when you leave. `access attach robot` brings you back.

## Commands and files

```sh
access robot 'make test 2>&1 | tail'                 # streams output, returns the exit code
access robot git commit -m "it's done"               # each argument arrives exactly as you gave it
access robot bash -s < setup.sh                      # input goes along, from a file or a pipe
access exec web1,web2,web3 -- systemctl is-active nginx    # one JSON result per machine
access exec robot --tail 20 -- make test             # only the last 20 lines, and the real exit code
```

One quoted string runs in your login shell there, as with ssh. Several words run in no shell, so there is nothing to quote twice. In a loop that reads a list from its input, add `-n` after the name, as with ssh.

```sh
access cp -r site robot:www                          # copies a folder, and sends only what changed
access cp 'robot:logs/*.gz' .
access edit robot /etc/app.toml --old 'port = 80' --new 'port = 443'
```

`access cp` sends many files at once and survives a lost network like everything else. As with rsync, `site/` means what is in the folder and `site` the folder itself, and a file with the same size and time counts as unchanged. It never deletes anything. It copies what a link to a file points to, and it leaves out links to folders and special files, and says so.

`eval "$(access completion zsh)"` in your `~/.zshrc` completes commands and the names of your machines. Homebrew and the Linux packages set that up for you.

## Ports

```sh
access forward robot 3000            # localhost:3000 here is port 3000 there
access forward robot --auto          # every port that a program there opens
access forward robot --socks 1080
access forward robot --reverse 8080  # port 8080 there reaches this machine
```

Forwarded connections survive a lost network too.

### Under ssh, and apps built on it

```sh
access ssh-config robot --install    # adds the host "robot.access" to ~/.ssh/config
ssh robot.access                     # also scp, sftp, git, rsync, VS Code
```

Plain ssh then runs through an access tunnel, so its session lasts through an outage or a new IP address. The desktop apps of Claude Code and Codex read the same file, so choose `robot.access` as the ssh host there. We tested ssh, scp and sftp this way, but not yet inside those two apps.

## Agents

The [agent guide](cmd/access/skill.md) maps every CLI command and MCP tool to a use case. An MCP client can call `access_guide` with `{}` to read it without contacting a host. The [Rust library](rust/README.md) embeds the client directly in a Tokio application.

```sh
claude mcp add access -- access mcp     # any agent that speaks MCP
access skill --install               # or a guide for those that run commands
```

`--install` puts the guide where the agents on this machine look for skills: Claude Code, Codex, Gemini CLI, OpenCode and Cursor. `access up` offers to do the same. `access skill` alone prints it, for any other agent.

### Choose a machine for a new job

Compare up to 16 saved hosts with unrestricted access. The CLI and MCP tool `access_capacity` make read-only requests in parallel. The default deadline is two seconds for the group.

```sh
access capacity build1,build2 --os linux --arch amd64 --min-memory-mib 4096
```

The JSON answer lists each host in order. Use the single name in `recommended` only if present. A timed-out host, a full host, a restricted key or an older server will have a status explaining why it was skipped. Check that the chosen host has the right project and tools. Passing the original comma-separated list to `access exec` would run the command on every host.

A host is skipped if its one-minute load reaches its CPU count or it reports memory pressure. The check scores each eligible host by the higher of two fractions, running jobs divided by the job limit and load divided by CPU count. The lowest score wins. Input order breaks ties. Hosts without a load measurement are considered last, using their job counts alone.

Linux estimates available MiB using the smaller of system availability and room under visible cgroup v2 limits. macOS reports memory pressure. Other systems may report job capacity alone. A positive memory minimum excludes hosts without a numeric estimate.

The result is advisory. No slot is reserved. Keep existing requests on their original host, including retries and recovery. A frozen host must respond again before access can recover its results.

To limit concurrency, set `--max-jobs N` on `access serve` or `access service install`. The default is 256 and the minimum is 1. A full server refuses new jobs with `too_many_jobs` and keeps lookup, cancellation and replay available. The limit counts jobs tracked by the current server process, including terminals. Other applications and processes left from a previous server are outside that count. Service installation restarts the server, so apply changes when idle and keep any existing listen and audit options.

Run `bench/run.sh capacity` to try twenty simultaneous clients against a temporary four-slot server on loopback. It checks the recommendation, a replay at the limit, cancellation and a retry after a slot opens.

### Recover a command after losing its reply

Choose a fresh request ID (16 to 64 letters, digits, `-` or `_`) before starting work. With the same key on the same host, check the job without submitting the command again.

```sh
access exec robot --id build-2027-01-02-a -- make test
access jobs robot --id build-2027-01-02-a
```

The lookup prints the job, including its current state. Its own exit code tells you whether the lookup succeeded. Check the job's `exit_code` for the command. The host retains completed jobs for at least 24 hours. A missing job may have expired or be invisible to your key. It does not prove that nothing ran.

- With MCP, use `access_exec` or `access_terminal` action `open` with `id`. Check with `access_job` action `lookup` and `request_id`. The same launch request during retention reuses the job. Changed arguments or changed buffered MCP stdin yield `id_conflict`. Streaming CLI input has no such check.
- Execution, wait and lookup return JSON text and structured content. Read `outcome` for `running`, `succeeded`, `failed` or `unknown`. A program can exit 7 even though MCP delivered its result successfully.
- Terminal `type` and `screen` take a job ID and reject a retry `id`. Check the screen before retyping after a disconnect.

### Recover on a second machine

If a laptop freezes, a second client can follow an existing job on a healthy worker. Prepare the handoff while you still have access. The host must advertise `job.observe` in `access info WORKER`. Use a dedicated reader identity if the backup already has broader permissions.

```sh
# On the backup, get its public key
access id
# On the worker, authorize that key for observation only and get the worker address
access authorize READER_KEY --op job.observe
access address
# On the backup, save the worker under the same name
access host add WORKER WORKER_ADDRESS
# On the original client, start once and share the returned job ID
access exec WORKER -n --wait 1s -- make test
access share WORKER JOB READER_KEY --ttl 30m
# On the backup, repeat to refresh the snapshot
access observe WORKER JOB
# On the original client, end the share early
access unshare WORKER JOB READER_KEY
```

Pass along just the host and job ID. The receipt also includes the expiry in Unix milliseconds. An observer sees the state, exit status and cleaned start and end of stdout and stderr. These may include secrets. Only share output the recipient may read. Observation grants no typing, control, job listing, file access or permission to delegate. It leaves existing permissions intact. A new share replaces the previous observer. Expiry, revocation or a worker service restart ends observation. This does not move a process or recover a frozen worker.

In MCP use `access_job` with actions `share` (job, reader, ttl_ms), `observe` (job) and `unshare` (job, reader). The [Rust client](rust/README.md) offers the same operations.

### Page through a file

For files up to 32 MiB, `access_read` with `snapshot: "new"` returns a token. Send it as `snapshot` with the next byte offset for every subsequent page. The host checks access again and returns bytes and the digest from the first read. Ordinary reads always read the current file. Use the returned digest as `if_match` for a conditional edit.

The token lasts at most one minute. Replacement or eviction can end it sooner. The cache holds at most 32 entries and 64 MiB of file data. On `snapshot_unavailable`, discard the earlier pages and start over. Use `access cp` for bulk transfers.

**Compatibility.** Check `access_info.features` for `fs.read.snapshot`, `exec.stdin_tag` and `job.observe`. Upgrade the server first. A 0.5.2 server accepts ordinary reads, lookup and commands without input from the new bridge, but rejects snapshot requests and buffered MCP stdin with `bad_request`. The new server accepts existing clients. For local measurements run `bench/run.sh pages /absolute/path/to/old/access` and `bench/run.sh agent`.

### Limit access and logging

Use `--audit-metadata` with `access serve` or `access service install` to omit arguments, scripts, file paths and network destinations from new audit lines. The log still records identity, request and job IDs, time, operation and errors. Existing logs, retained job metadata and output are unchanged. Keep secrets out of arguments and IDs.

This example gives an agent a one-hour grant for a specific command and path.

```sh
access grant robot ed25519:… --ttl 1h --exec 'git status' --path /srv/app
```

The agent sets `ACCESS_GRANT` to the token that this prints. Exec rules prevent accidents. They do not contain hostile code, so use a separate user or container for that.

## Measurements

All programs run in one container over the same emulated network. OpenSSH 10.6, mosh 1.4.0, Apple silicon.

| | ssh | mosh | access |
|---|---|---|---|
| Run one command, 100 ms round trip | 1,163 ms | | **103 ms** (204 ms the first time) |
| The same with ssh's ControlMaster open | 203 ms | | **103 ms** |
| Download 150 MB, 200 Mbit/s, 100 ms round trip | 108 Mbit/s | | **169 Mbit/s** |
| The same with 1% packet loss | 3.1 Mbit/s | | **160 Mbit/s** |
| Copy 2,000 small files, 100 ms round trip | 3.1 s (rsync) | | **1.5 s** |
| Copy them again, with nothing changed | 1.9 s (rsync) | | **0.6 s** |
| See a typed letter, 5% packet loss, median | 169 ms | under 1 ms | under 1 ms |
| Come back after 5 s without a network | 3.5 s | **0.07 s** | 0.08 s |
| Come back after 20 s without a network | 14.1 s | 2.1 s | **0.11 s** |
| Ctrl-C while output floods 10 Mbit/s | 872 ms | 73 ms | **63 ms** |
| Data for 12 lines repainted 10 times a second | 10.4 kB/s | **2.0 kB/s** | 3.0 kB/s |

One command cannot take less than one round trip, and access needs exactly one.

`bench/run.sh` repeats all of this, and `bench/run.sh record` makes the recording. Both need Docker and Go. To compare ssh and access on your own connection, run `access race robot`. On a fast local network, expect little difference: at a 0.5 ms round trip and without a speed limit, ssh reached 6.4 Gbit/s and access 7.1.

## Limits

- **A replacement for mosh's ideas.** Mosh showed in 2012 how to sync a screen and predict typing. It also uses less data. access adds scrollback, images, commands, files, port forwarding, TCP when UDP is blocked, and Windows.
- **Compatible with ssh.** There is no agent forwarding and no `authorized_keys`. Each server runs as one user.
- **A VPN.** access connects straight to the machine, encrypted, and needs no tunnel for that. Tailscale joins whole networks. access reaches one machine at a time, and the two work well together.
- **Finished.** The tests run on real Windows, but nobody has used the Windows version for daily work yet.

## Develop

```sh
go test ./...
python3 conformance/decode.py     # a second decoder, checked against test vectors
cargo test --manifest-path rust/Cargo.toml
scripts/build.sh 0.5.0            # all six builds in dist/
```

Access is written in Go. [access-client](rust/README.md) is a client library for Rust programs.

[SPEC.md](SPEC.md) describes the protocol in enough detail to write another implementation. [CONTRIBUTING.md](CONTRIBUTING.md) says what would help most. Report security problems as described in [SECURITY.md](SECURITY.md).
