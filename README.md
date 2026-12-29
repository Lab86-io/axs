# axs

Your shell should outlive your Wi-Fi.

axs is a new remote shell for people and agents. What you type appears at once, and what you started keeps running when the connection drops. One file is the client, the server and an MCP bridge, for Linux, macOS and Windows.

![ssh and axs on the same bad connection, which disappears for six seconds](site/demo.gif)

This is a recording of both programs on one emulated link: about 120 ms there and back, 5% of packets lost, and no network from second 10 to second 16. axs is back 0.34 s after the network, and ssh 4.9 s after it. We made nine recordings with version 0.2.0 and kept the one where ssh took its median time. You can [make your own](#measurements).

> **This is a prototype, and nobody outside the project has audited it.** The encryption is standard TLS 1.3 and QUIC, but everything around it is new. Run it on a private network, next to ssh.

## Install

Linux and macOS:

```sh
curl -fsSL https://github.com/Lab86-io/axs/releases/latest/download/install.sh | sh
```

Windows, in PowerShell:

```powershell
irm https://github.com/Lab86-io/axs/releases/latest/download/install.ps1 | iex
```

With Go: `go install github.com/Lab86-io/axs/cmd/axs@latest`.

Then point it at a machine that you can already reach with ssh. If you use Tailscale, read [the next section](#tailscale) first, because it is even less work.

```sh
axs up you@robot      # installs the server there and saves the machine as "robot"
axs robot             # opens a terminal
```

`axs up` needs no root. It copies the program over ssh, starts it as a user service, and exchanges keys inside the ssh connection, so you never have to trust an unknown key. Port 7422 should be open for UDP and TCP. If it is closed, axs travels inside ssh instead.

To set up a Windows machine, install axs there and run:

```powershell
axs authorize ed25519:…        # the key that "axs id" prints on your machine
axs service install            # start it now and at every login
axs address                    # what to pass to "axs host add" on your machine
```

## Tailscale

Run this on each of your machines:

```sh
axs service install --tailnet
```

Now `axs robot` works from every other machine of yours, by the name it has in Tailscale. There is nothing to copy and no key to accept.

- The server listens on the Tailscale address only, so nobody on the internet or your local network can reach it.
- `--tailnet` lets in devices that belong to your own Tailscale account. Shared devices, tagged devices and other people on the tailnet stay out. To let in one device only, use `axs authorize tailnet:laptop`.
- Tailscale says which device is asking. The server then calls that device back and checks its key, so a container or a network behind it cannot get in under its name. **Any user on that device can**, so think twice if you share a computer.
- `axs authorize` lists who got in. `axs revoke laptop` throws a device out and keeps it out.

`axs up you@robot --tailnet` does the same over ssh.

## Find a machine

```sh
axs                  # type a few letters, press Enter, and you are on the machine
axs find             # the same list as text, or as JSON with --json
```

The list has your saved machines, your tailnet and the local network. It says which ones are ready, which run axs but do not let you in, and which have no axs yet. For those last ones, the search offers to set it up.

On a local network without Tailscale nothing proves who answers, so axs shows such a machine but does not connect until you have checked its key.

## Terminals

```sh
axs robot                    # open one. Closing the window leaves it running
axs attach robot             # come back to it, from any machine with your key
axs robot htop               # run one program
```

- If the network disappears, keep typing. Every key arrives exactly once when it returns.
- Lines that scroll away land in your own terminal's scrollback.
- Ctrl-V with an image on the clipboard copies it to the machine and types its path. Dragging a file into the window does the same.
- `axs show report.html`, run on the machine, asks to open that file or link on yours.
- Enter, then `~.` leaves. Enter, then `~?` lists the other keys.

`axs ui` shows all your machines and terminals in a browser. `axs ui --listen 100.x.y.z --qr` does so on your phone, over a private network such as Tailscale.

## Commands and files

```sh
axs run robot -c 'make test 2>&1 | tail'          # streams output, returns the exit code
axs exec web1,web2,web3 -- systemctl is-active nginx    # one JSON result per machine
axs edit robot /etc/app.toml --old 'port = 80' --new 'port = 443'
```

After `--`, arguments arrive exactly as you gave them. No remote shell sees them, so there is nothing to quote.

## Ports

```sh
axs forward robot 3000            # localhost:3000 here is port 3000 there
axs forward robot --auto          # every port that a program there opens
axs forward robot --socks 1080
axs forward robot --reverse 8080  # port 8080 there reaches this machine
```

Forwarded connections survive a lost network too.

### Under ssh, and apps built on it

```sh
axs ssh-config robot --install    # adds the host "robot.axs" to ~/.ssh/config
ssh robot.axs                     # also scp, sftp, git, rsync, VS Code
```

Plain ssh then runs through an axs tunnel, so its session lasts through an outage or a new IP address. The desktop apps of Claude Code and Codex read the same file, so choose `robot.axs` as the ssh host there. We tested ssh, scp and sftp this way, but not yet inside those two apps.

## Agents

```sh
claude mcp add axs -- axs mcp     # any agent that speaks MCP
axs skill                         # or instructions for one that runs commands
```

Errors say whether the command ran and whether to try again. A command sent twice with the same `--id` (16 to 64 letters, digits, `-` or `_`) runs once. To lend an agent less than you have:

```sh
axs grant robot ed25519:… --ttl 1h --exec 'git status' --path /srv/app
```

The agent sets `AXS_GRANT` to the token that this prints. Exec rules prevent accidents. They do not contain hostile code, so use a separate user or container for that.

## Measurements

All programs run in one container over the same emulated network. OpenSSH 10.6, mosh 1.4.0, Apple silicon.

| | ssh | mosh | axs |
|---|---|---|---|
| Run one command, 100 ms round trip | 1,164 ms | | **104 ms** (204 ms the first time) |
| The same with ssh's ControlMaster open | 203 ms | | **104 ms** |
| Download 150 MB, 200 Mbit/s, 100 ms round trip | 105 Mbit/s | | **168 Mbit/s** |
| The same with 1% packet loss | 2.4 Mbit/s | | **161 Mbit/s** |
| See a typed letter, 5% packet loss, median | 181 ms | under 1 ms | under 1 ms |
| Come back after 5 s without a network | 3.6 s | 0.07 s | 0.07 s |
| Come back after 20 s without a network | 13.9 s | 2.1 s | **0.11 s** |
| Ctrl-C while output floods 10 Mbit/s | 858 ms | **69 ms** | 84 ms |
| Data for 12 lines repainted 10 times a second | 10.5 kB/s | **2.0 kB/s** | 3.0 kB/s |

One command cannot take less than one round trip, and axs needs exactly one.

`bench/run.sh` repeats all of this, and `bench/run.sh record` makes the recording. Both need Docker and Go. To compare ssh and axs on your own connection, run `axs race robot`. On a fast local network, expect little difference.

## What axs is not

- **A replacement for mosh's ideas.** Mosh showed in 2012 how to sync a screen and predict typing. It also uses less data. axs adds scrollback, images, commands, files, port forwarding, TCP when UDP is blocked, and Windows.
- **Compatible with ssh.** There is no scp, no agent forwarding and no `authorized_keys`. Each server runs as one user.
- **A VPN.** axs connects straight to the machine, encrypted, and needs no tunnel for that. It does not find a way through a router. Tailscale does, and the two work well together.
- **Finished.** The tests run on real Windows, but nobody has used the Windows version for daily work yet.

## Develop

```sh
go test ./...
python3 conformance/decode.py     # a second decoder, checked against test vectors
scripts/build.sh 0.3.0            # all six builds in dist/
```

[SPEC.md](SPEC.md) describes the protocol in enough detail to write another implementation. [CONTRIBUTING.md](CONTRIBUTING.md) says what would help most. Report security problems as described in [SECURITY.md](SECURITY.md).
