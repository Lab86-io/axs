# Security

Access is a prototype that nobody outside the project has audited. Please try to break it.

## Report a problem

Use "Report a vulnerability" under this repository's Security tab. Please do not open a public issue for something that can be exploited. You should hear back within a week.

## What counts

Access promises the following. Anything that breaks one of these is a vulnerability.

- **Someone on the network** cannot read or change traffic, and cannot run a request a second time by sending its packets again.
- **Someone without an authorized key** can only make the server do a small and limited amount of work.
- **A key with limited permissions** cannot use other operations, start other commands, reach files outside its paths, or open tunnels to other addresses. Revoking a key closes its open terminals and tunnels within seconds.
- **A job observer** can read only snapshots explicitly shared with its authenticated key. Each operation checks host authorization and the current share. Output can include secrets. Observation adds no control or file rights. Revocation stops subsequent snapshots, and it cannot erase data already delivered.
- **A machine you connect to** cannot send control codes to your terminal, read your clipboard or files, start programs on your side, or open anything there without asking. The exception is what you allowed with `access host trust`.
- **A web page in your browser** cannot use `access ui`.
- **On a tailnet** (`access authorize tailnet`), a device of another account, a shared or tagged device, or a container or network behind one of your own devices cannot get in. A device that you revoked stays out.
- **Someone who does not know the code that `access pair` shows** cannot get in, and cannot put themselves between the two machines. Five wrong codes, ten minutes or one success end it. Watching the network does not help to guess the code later.
- **The relay, and whoever runs it or breaks into it,** cannot read or change traffic, get into a machine, or pose as one. It learns public keys of machines, network addresses, and when and how much is sent. It can also refuse to work.
- **Someone who knows a machine's public key** can send it a greeting through the relay, as they could through an open port, and gets no further without an authorized key. They do not learn its network address.
- **Someone who asks which machines run access** learns a server's name, its public key, its version and whether it waits for a code, and only from a private address. They cannot use a server to flood someone else.

## What does not count

- An allowed command that itself runs other programs or writes files. Exec rules prevent accidents and are not a sandbox.
- Whatever another program running as your own user can do. It can read `~/.access`, as it can read `~/.ssh`.
- A machine that you connect to seeing what you type on it.
- With `access authorize tailnet`, another user on one of your own devices getting in. The rule trusts devices, not people. It also trusts Tailscale to say which device has which address.
