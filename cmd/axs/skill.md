---
name: axs
description: Run commands, edit files and use terminals on remote machines with axs. Use it instead of ssh when the host is listed as ready by `axs find`.
---

# axs

`axs` runs things on other machines. Jobs live on the host, so a dropped
connection, a closed laptop or a cancelled call never kills them.

## Find a machine

    axs find --json              # or: axs find TEXT

Use any `name` whose `state` is `ready` as HOST. `not allowed` and `no axs` mean that the owner has to set something up. Tell them, and do not try to change it yourself. The simplest way for them is `axs pair` on that machine.

`USER@HOST` works as with ssh if axs runs there as USER. It always acts as that one user, so for another one you get `wrong_user` and nothing is done.

`offline` means that the machine cannot be reached now. It may be switched off or have no network, or axs may not run there. Try again later, and tell the owner if it stays that way.

## Choose a host for new work

If several saved hosts are suitable, use `axs capacity HOST1,HOST2 --timeout 2s` or MCP `axs_capacity` with `host` set to the same list. You can require `--os linux`, `--arch amd64` or a memory estimate such as `--min-memory-mib 4096`. Only unrestricted keys can see capacity. Older hosts return `unsupported`.

Read `recommended` and check the project exists there. If no host is recommended, check the individual statuses. The check does not launch or reserve anything. Pass just the chosen host to exec. Passing a list starts one job on every host. After any launch attempt keep its request ID and host together. Never assume a timeout makes it safe to repeat the work on another machine.

## Run a command

    axs exec HOST -- git -C /srv/app status --short
    axs exec HOST --tail 40 -c 'cd /srv/app && make test'
    axs exec web1,web2,web3 -- uptime

- `axs exec HOST "one quoted command line"` is the same as `-c`. Both run in the login shell of that machine, as with ssh. For another shell, name it: `-- bash -c '...'`.
- After `--`, arguments arrive exactly as given. No remote shell parses them, so never add extra quoting. Use `-c` when you need pipes or `&&`.
- It prints one JSON object: `state`, `exit_code`, `stdout.data`, `stderr.data`. With several hosts, one line each.
- `state` is `running` if the job outlives `--wait` (default 60s). It keeps going. Follow it with `axs wait HOST JOB`.
- Long output keeps its start and end. `stdout.omitted` gives the missing byte range. Read it with `axs output HOST JOB --offset N --limit N`.
- `--tail 20` shows only the last 20 lines of each output, and `--head 20` the first. Unlike `| tail`, this keeps the exit code, and the rest stays readable with `axs output`.
- Piped input and heredocs reach the command: `axs exec HOST -- bash -s < script.sh`. Inside a loop or script that is itself read from stdin, add `-n`, or the command takes the rest of it.
- Add `--clean` for tools that draw progress bars.
- Do not wrap commands in `nohup`, `tmux` or `&`. Use `--wait 1s` to start something and move on.

## When something fails

Errors are JSON too, on stderr, with exit code 255. Read two fields:

- `executed`: `no` means nothing happened. `yes` means it happened. `unknown` means check first.
- `retry`: `same_id` means run it again with the same `--id` and it will not run twice. `after_change` means fix the request. `never` means stop.

To make an important command safe to repeat, choose the id yourself:
`axs exec HOST --id deploy-2026-01-05-a -- ./deploy.sh`

If the reply is lost, check first with `axs jobs HOST --id deploy-2026-01-05-a` using the same client key. This only looks up the original command. Inspect its state and exit code. A missing job can mean it expired or is inaccessible. Never assume a missing job makes it safe to run again.

The host remembers completed jobs for at least 24 hours. Repeating an identical request during retention returns the original job with `replayed: true`. Keep all arguments and stdin identical. CLI streams cannot be checked for changed input.

With MCP, supply `id` to `axs_exec` or `axs_terminal` action `open`. Use `axs_job` action `lookup` with `request_id` to recover the result. Check `outcome` even when the tool succeeds. If terminal input delivery is uncertain, inspect the screen before typing again. Only `open` takes a retry ID. Check `axs_info.features` for `exec.stdin_tag` before sending buffered stdin. Older hosts reject it.

## Files

When `axs_info.features` includes `fs.read.snapshot`, page through a file up to 32 MiB with `axs_read` and `snapshot: "new"`. Pass the returned token as `snapshot` on later reads of that path. Advance the offset by the returned byte length. On `snapshot_unavailable`, discard the earlier pages and start over. Omit the token for a fresh read.

    axs read HOST /etc/hosts
    axs edit HOST '~/app/config.toml' --old 'port = 80' --new 'port = 8080'
    axs write HOST '~/notes.txt' --if-match SHA256 < local.txt

Quote a path that starts with `~`, as above. Otherwise your own shell fills in the home folder of this machine, not of HOST. The same goes for `--cwd`.

`edit` fails if the old text is missing or appears twice. `--if-match` refuses to overwrite a file that changed since you read it. Prefer these to `sed` and heredocs.

To copy whole files or folders, use `cp`. It skips what has not changed, so it is cheap to repeat:

    axs cp ./dist HOST:/srv/app/          # makes /srv/app/dist
    axs cp ./dist/ HOST:/srv/app          # a slash at the end: only what is in it
    axs cp HOST:/var/log/app.log .

## Give work to an agent on the other machine

    axs ask HOST -p "Find out why the nightly backup failed"

This starts the coding agent that is installed there and prints its answer. Use it for work that needs many steps on that machine. Add `--with codex` or another name to choose one, and `--cwd DIR` for its folder.

## Programs that need a terminal

    axs exec HOST --pty --wait 1s -- python3      # note the job id
    axs type HOST JOB --text 'print(2**100)' enter
    axs screen HOST JOB

`type` presses keys and prints the screen that results. Keys: `enter tab esc up down left right backspace ctrl-c alt-x f1`. A person can watch or take over with `axs attach HOST JOB`.

## Ports

    axs ports HOST                    # what is listening there
    axs forward HOST 3000             # localhost:3000 here reaches port 3000 there

`forward` runs until stopped, so start it in the background.

## Limits

`axs info HOST` shows what this key may do. `forbidden` means the owner did not allow it. Do not look for a way around it. Ask.
