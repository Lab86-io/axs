# Security

axs is a prototype that nobody outside the project has audited. Please try to break it.

## Report a problem

Use "Report a vulnerability" under this repository's Security tab. Please do not open a public issue for something that can be exploited. You should hear back within a week.

## What counts

axs promises the following. Anything that breaks one of these is a vulnerability.

- **Someone on the network** cannot read or change traffic, and cannot run a request a second time by sending its packets again.
- **Someone without an authorized key** can only make the server do a small and limited amount of work.
- **A key with limited permissions** cannot use other operations, start other commands, reach files outside its paths, or open tunnels to other addresses. Revoking a key closes its open terminals and tunnels within seconds.
- **A machine you connect to** cannot send control codes to your terminal, read your clipboard or files, start programs on your side, or open anything there without asking. The exception is what you allowed with `axs host trust`.
- **A web page in your browser** cannot use `axs ui`.

## What does not count

- An allowed command that itself runs other programs or writes files. Exec rules prevent accidents and are not a sandbox.
- Whatever another program running as your own user can do. It can read `~/.axs`, as it can read `~/.ssh`.
- A machine that you connect to seeing what you type on it.
