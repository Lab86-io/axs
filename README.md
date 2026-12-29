# axs

Your shell should outlive your Wi-Fi.

axs is a new remote shell for people and agents. What you type appears at once, and what you started keeps running when the connection drops. One file is the client, the server and an MCP bridge, for Linux, macOS and Windows.

![ssh and axs on the same bad connection, which disappears for six seconds](site/demo.gif)

This is a recording of both programs on one emulated link: about 120 ms there and back, 5% of packets lost, and no network from second 10 to second 16. axs is back 0.34 s after the network, and ssh 4.9 s after it. We made nine recordings and kept the one where ssh took its median time. You can [make your own](#measurements).

> **This is a prototype, and nobody outside the project has audited it.** The encryption is standard TLS 1.3 and QUIC, but everything around it is new. Run it on a private network, next to ssh.

## Install

Linux and macOS:

```sh
curl -fsSL https://github.com/jjalangtry/axs/releases/latest/download/install.sh | sh
```

Windows, in PowerShell:

```powershell
irm https://github.com/jjalangtry/axs/releases/latest/download/install.ps1 | iex
```

With Go: `go install github.com/jjalangtry/axs/cmd/axs@latest`.

Then point it at a machine that you can already reach with ssh:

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

Forwarded connections survive a lost network too. `axs ssh-config robot` prints settings that send plain ssh, and everything built on it, through such a tunnel.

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
| Run one command, 100 ms round trip | 1,166 ms | | 104 ms (205 ms the first time) |
| The same with ssh's ControlMaster open | 204 ms | | 104 ms |
| See a typed letter, 5% packet loss, median | 176 ms | under 1 ms | under 1 ms |
| Come back after 5 s without a network | 3.6 s | **0.07 s** | 0.26 s |
| Come back after 20 s without a network | 14.1 s | 2.1 s | **0.27 s** |
| Ctrl-C while output floods 10 Mbit/s | 855 ms | **64 ms** | 72 ms |
| Data for 12 lines repainted 10 times a second | 10.6 kB/s | **2.0 kB/s** | 3.0 kB/s |

`bench/run.sh` repeats all of this, and `bench/run.sh record` makes the recording. Both need Docker and Go. To compare ssh and axs on your own connection, run `axs race robot`. On a fast local network, expect little difference.

## What axs is not

- **A replacement for mosh's ideas.** Mosh showed in 2012 how to sync a screen and predict typing. It also recovers faster from short outages and uses less data. axs adds scrollback, images, commands, files, port forwarding, TCP when UDP is blocked, and Windows.
- **Compatible with ssh.** There is no scp, no agent forwarding and no `authorized_keys`. Each server runs as one user.
- **Finished.** The Windows version passes its tests under Wine, but nobody has run it on a real Windows machine yet.

## Develop

```sh
go test ./...
python3 conformance/decode.py     # a second decoder, checked against test vectors
scripts/build.sh 0.2.0            # all six builds in dist/
```

[SPEC.md](SPEC.md) describes the protocol in enough detail to write another implementation. [CONTRIBUTING.md](CONTRIBUTING.md) says what would help most. Report security problems as described in [SECURITY.md](SECURITY.md).
