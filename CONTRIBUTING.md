# Contributing

## What would help most

1. **Use it on Windows** and report what breaks. So far only the tests have run there.
2. **Try to break it.** [SECURITY.md](SECURITY.md) lists what it promises.
3. **Write a second implementation** from [SPEC.md](SPEC.md), or part of one. Where the text left you guessing, open an issue. That is a bug in the text.
4. **Run `axs race` and `bench/run.sh`** on connections and machines unlike ours, and share the results, especially where axs loses.

## Changing the code

```sh
go test -race ./...
go vet ./... && GOOS=windows go vet ./... && GOOS=linux go vet ./...
python3 conformance/decode.py
```

- A bug fix comes with a test that fails without it.
- A change to the protocol starts in SPEC.md. Until version 1, it may break older versions, but it must say so.
- A claim about speed comes with a measurement that `bench/run.sh` can repeat.
- New dependencies need a good reason. This program runs commands on other people's machines.

The code is in `internal/`: `link` (QUIC and TCP), `wire` (messages), `screen` (terminal state and its encoding), `server`, `client`, `term` (your terminal), `tailnet` (what Tailscale knows about devices) and `pipe` (tunnels that survive drops). `internal/quic` is a copy of quic-go with another congestion control. Change nothing there except `bbr.go`, and use `scripts/vendor-quic.sh` to update it. `cmd/axs` is the command line.
