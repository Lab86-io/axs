---
name: axs
description: Run commands, edit files and use terminals on remote machines with axs. Use it instead of ssh when the host is listed as ready by `axs find`.
---

# axs

`axs` runs things on other machines. Jobs live on the host, so a dropped
connection, a closed laptop or a cancelled call never kills them.

## Find a machine

    axs find --json              # or: axs find TEXT

Use any `name` whose `state` is `ready` as HOST. `not allowed` and `no axs` mean that the owner has to set something up. Tell them, and do not try to change it yourself.

## Run a command

    axs exec HOST -- git -C /srv/app status --short
    axs exec HOST -c 'cd /srv/app && make test 2>&1 | tail -40'
    axs exec web1,web2,web3 -- uptime

- After `--`, arguments arrive exactly as given. No remote shell parses them, so never add extra quoting. Use `-c` when you need pipes or `&&`.
- It prints one JSON object: `state`, `exit_code`, `stdout.data`, `stderr.data`. With several hosts, one line each.
- `state` is `running` if the job outlives `--wait` (default 60s). It keeps going. Follow it with `axs wait HOST JOB`.
- Long output keeps its start and end. `stdout.omitted` gives the missing byte range. Read it with `axs output HOST JOB --offset N --limit N`.
- Add `--clean` for tools that draw progress bars.
- Do not wrap commands in `nohup`, `tmux` or `&`. Use `--wait 1s` to start something and move on.

## When something fails

Errors are JSON too, on stderr, with exit code 255. Read two fields:

- `executed`: `no` means nothing happened. `yes` means it happened. `unknown` means check first.
- `retry`: `same_id` means run it again with the same `--id` and it will not run twice. `after_change` means fix the request. `never` means stop.

To make an important command safe to repeat, choose the id yourself:
`axs exec HOST --id deploy-2026-01-05-a -- ./deploy.sh`

## Files

    axs read HOST /etc/hosts
    axs edit HOST ~/app/config.toml --old 'port = 80' --new 'port = 8080'
    axs write HOST ~/notes.txt --if-match SHA256 < local.txt

`edit` fails if the old text is missing or appears twice. `--if-match` refuses to overwrite a file that changed since you read it. Prefer these to `sed` and heredocs.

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
