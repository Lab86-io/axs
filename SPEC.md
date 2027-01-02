# Access protocol version 0

Draft 0.7, January 2027. "Must" and "must not" are requirements.

**Breaking change in 0.7.0.** Upgrade clients, workers and relays together. The protocol names, discovery packets, pairing and grant labels, and job ID namespace have changed. A client cannot use the new request-ID lookup to check an earlier launch. Finish outstanding jobs before upgrading. Recreate temporary grants after the upgrade.

Access opens terminals, runs commands, moves files and forwards ports on remote machines. It covers the same ground as SSH, but it assumes that links drop, that programs repaint whole screens, and that the caller is often a program which retries, runs many things at once and cannot answer a prompt.

## 1. What changes from SSH

| | SSH | Access |
|---|---|---|
| Round trips to the first result | about 8 to 10 | 2 on first contact, 1 afterwards |
| Terminal output | every byte the program wrote, in order | the newest screen, as a change from the last one you have |
| A lost packet | everything behind it waits | the next frame replaces it |
| Typing | shown after a round trip | shown at once, then confirmed |
| Connection drops | the shell usually dies | the shell, jobs and tunnels continue, and clients resume |
| Command format | one string, parsed by the remote shell | an argument list, passed exactly |
| Retrying | may run the command twice | the same request id runs at most once |
| Result | a byte stream and an exit code | state, exit code, signal, duration, separate bounded outputs |
| Unknown host | interactive prompt | the key is part of the address |
| Access | a whole account per key | operations, commands, paths, ports and an expiry per key |

Access does not define any cryptography. It uses TLS 1.3 as published.

## 2. Transport

The default port is 7422, for both UDP and TCP. The ALPN name is `access/0`.

A connection offers four things: bidirectional streams opened by the client, one-way streams opened by the server, unordered datagrams that may be lost, and an error when the link fails. Each request uses one bidirectional stream, so a slow request does not delay another.

### 2.1 QUIC

- QUIC version 1 (RFC 9000) with TLS 1.3 (RFC 9001) and datagrams (RFC 9221).
- Endpoints must send initial packets of at most 1200 bytes, so that Access works across tunnels with a 1280-byte MTU.
- Endpoints should use a congestion control that does not take every lost packet for a full network, such as BBR. They should let a stream have 16 MiB under way, or a fast and distant link stays partly idle.
- A client completes the handshake before the server does. If its last packets are lost until the server gives up, the client may not notice, since QUIC forbids it to repeat a request before the handshake is confirmed. Until it has heard from the server, it should therefore send a datagram of at least 64 bytes, all zero, about once a second. A server ignores that, or answers with a stateless reset if it no longer has the connection.

### 2.2 TCP

Some networks block UDP. A server should therefore also accept TLS 1.3 over TCP on the same port number. A client should try UDP first, start TCP as well if UDP has not answered within about a second, and remember for some minutes that a network needed TCP. TCP carries no early data.

After the TLS handshake, both sides send records: a 1-byte type, a 4-byte big-endian stream number, a 4-byte big-endian length, then the payload, at most 16 KiB.

| Type | Name | Payload |
|---|---|---|
| 1 | open | none. Always the first record of a stream |
| 2 | data | stream bytes |
| 3 | fin | none. Clean end of the sender's side |
| 4 | reset | none. The sender abandoned its side |
| 5 | stop | none. The receiver wants no more data |
| 6 | window | 4-byte count of additional bytes the sender may send |
| 7 | datagram | datagram bytes, on stream 0 |
| 8 | ping | 8 bytes, on stream 0 |
| 9 | pong | the bytes of a ping, on stream 0 |

- Client streams have odd numbers and server streams have even ones. Server streams are one-way.
- Numbers grow and are never used again. Records for a stream that was not opened, or is over, are ignored, because they may cross with its end.
- Each stream starts with a window of 1 MiB. A peer that sends more than it was allowed has broken the connection.
- A receiver must bound the work that pings cause. It may answer only the newest one.
- A server may stop reading from a client that it has not let in yet while much of what the client sent is still unread. It goes on once it has let the client in or has read more.

The same records work over any byte pipe, such as `ssh HOST access pipe`. TLS still runs end to end inside the pipe.

### 2.3 Datagrams

A datagram is a 1-byte kind and a payload, under 1000 bytes in total. Kind 1 is a ping, which the peer returns as kind 2. Kind 3 confirms a screen frame (section 8.3). Kind 4 carries keys to a silent host (section 8.4). Losing a datagram must never affect correctness.

### 2.4 Discovery

A client can ask whether a server is at an address, or send the question to a broadcast address. The question is one UDP packet of at least 512 bytes to the server's port:

`00` `access who 0` `0A`, 8 random bytes, then zeros.

The server answers with `01` `access who 0` `0A`, the same 8 bytes, and JSON: `{"name":"robot", "key":"ed25519:…", "software":"access/0.7.0"}`. QUIC never sends a packet that starts with these bytes, so both share the port.

- An answer must not be longer than the question. Otherwise a server could be used to flood someone else.
- A server should answer private, link-local and tailnet addresses only.
- **An answer proves nothing.** A client may use the key in it only if the network itself proves who has the address, as WireGuard does on a tailnet. Otherwise the user must confirm the key in another way.

## 3. Identity

- An identity is an Ed25519 key, written `ed25519:` followed by the unpadded base64url public key.
- Each side presents its key in a self-signed X.509 certificate. Names and validity dates in the certificate have no meaning. Both sides must present one.
- A host address is `access://<base64url key>@<host>[:<port>]`. A client must refuse a server whose key differs from the address. It must not offer to continue.
- Without a host and port, as in `access://<base64url key>@`, the address says only who the host is. A relay (section 14) then has to know where.

## 4. Framing

Every stream carries frames: a 1-byte type, a 4-byte big-endian length, then the payload. Payloads are at most 1 MiB.

| Type | Name | From | Payload |
|---|---|---|---|
| 1 | request | client | JSON. Always the first frame |
| 2 | event | either | JSON |
| 3 | stdout | server | bytes |
| 4 | stderr | server | bytes |
| 5 | stdin | client | bytes. In `job.live`, an 8-byte offset comes first |
| 6 | control | client | JSON: `{"signal":"INT"}`, `{"resize":{"rows":24,"cols":80}}` or `{"ack":12}` |
| 7 | data | either | file, output or tunnel bytes |
| 8 | history | server | lines that left a live screen (section 8.4) |
| 9 | ack | either | 8-byte count of tunnel bytes received |

For `exec` and `job.attach`, the end of the client's side of the stream is the end of input. A stream reset is never an end of input. A receiver must treat data cut off by a reset as incomplete.

One-way streams are the exception. They carry a single screen frame and no framing (section 8.2).

## 5. Requests

```json
{"v":0, "op":"exec", "id":"4f0c…", "ts":1798510771620, "grant":"…", "params":{…}}
```

- `id`: 16 to 64 characters of `[A-Za-z0-9_-]`, chosen at random by the client.
- `ts`: client time in Unix milliseconds. The server must refuse a request more than 5 minutes from its own clock (`stale`).
- `grant`: optional, see section 11.
- The server must reject unknown fields in `params`, permission files and grants. A misspelled limit then fails instead of being ignored.
- A server should accept at most 64 KiB in a request from a key that it does not list.

### 5.1 At most once

This rule is what makes retries, and early data, safe.

- For every operation that changes something, the server must remember the pair (client key, `id`) and must not perform it again.
- A repeat with identical `params` returns the original outcome. A repeat with different `params` fails with `id_conflict`.
- `exec` records are written to disk before the process starts and are kept for at least 24 hours. Records for other operations are kept for at least 15 minutes. Both exceed the 10-minute span in which a request can be fresh.
- Ids of `job.attach`, `job.live`, `tcp` and `tcp.listen` are single-use, because those streams carry input. What they resume is named inside `params` instead.
- A client that loses its connection retries with the same `id` and a new `ts`.
- A refusal may only be about the attempt that it answers. The server checks permissions, for example, before it looks up the `id`. So if an earlier attempt may have reached the server, a client must report `unknown` instead of `no`. The exceptions are errors that the server remembers for the `id`: `spawn_failed`, `unsafe_argument`, `not_found` from `exec`, `precondition_failed`, `no_match`, `ambiguous` and `not_running`.
- Input counts too. If the server rejects early data, or the first attempt at an `exec` is lost before `started`, the client must send the input again from its first byte.

### 5.2 Early data

A client may send any request as TLS 0-RTT data. An attacker can capture and resend such packets, but the copy is either a duplicate (5.1) or stale (`ts`). A server must not accept session tickets issued before it restarted, unless it also kept every record from section 5.1.

Early data has no forward secrecy. Clients should offer a way to turn it off.

## 6. Events and errors

`{"type": "started" | "exit" | "result" | "error" | …, "result": …, "error": …}`

Every error answers two questions: did it happen, and may I retry?

```json
{"code":"precondition_failed", "message":"…", "executed":"no", "retry":"after_change"}
```

- `executed`: `no`, `yes` or `unknown`. A client that loses contact after sending must report `unknown`, never `no`.
- `retry`: `same_id`, `after_change` or `never`.

Codes:

- Requests: `unauthorized` `forbidden` `stale` `id_conflict` `bad_request` `bad_version` `unknown_op` `internal` `join` `join_failed` `not_pairing` `pair_failed`
- Jobs: `not_found` (no such program) `bad_cwd` `spawn_failed` `unsafe_argument` `too_many_jobs` `no_such_job` `not_running` `not_reading` `no_screen` `too_many_viewers`
- Files: `not_found` `snapshot_unavailable` `precondition_failed` `no_match` `ambiguous` `body_mismatch` `body_interrupted` `not_a_file` `is_symlink` `too_large` `os_denied` `io_error`
- Tunnels: `connect_failed` `listen_failed` `no_such_conn` `too_many_connections` `reset`
- Added by clients: `unreachable` `connection_lost` `host_key_mismatch` `bad_response`

## 7. Commands and jobs

### 7.1 exec

| Param | Meaning |
|---|---|
| `argv` | Program and arguments. The server must not pass them through a shell |
| `script` | Instead of `argv`: text for the user's login shell, as with SSH, or for PowerShell on Windows. If that shell cannot run commands, such as `nologin`, the server uses `/bin/sh`. For a certain shell, name it in `argv` |
| `cwd`, `env` | Working directory (default: home) and extra variables |
| `stdin` | `true` if stdin frames follow. Otherwise the command reads from `/dev/null`. A client should read the answer while it sends, because a command may end before its input does |
| `stdin_tag` | Optional repeat marker for buffered stdin. A client that supplies it uses the lowercase SHA-256 hex digest of the input so changed input changes the request parameters. It is for matching retries only. The server streams the input and does not verify it against the marker. Older hosts refuse the field. Do not retry without it |
| `pty` | `{"rows","cols","term","cell_w","cell_h","raw"}` to run in a terminal. Without `argv` or `script`, it runs the login shell |
| `timeout_ms` | Stop the job after this long |
| `wait_ms` | Return a `running` result after this long. Counted from the end of stdin |
| `stream` | `true` for live stdout and stderr frames, then `exit`. Otherwise a single `result` |
| `head`, `tail` | Bytes of each output to include. Default 8192 each, at most 65536 together |
| `clean` | `true` to drop escape sequences and overwritten progress lines from the result |

Every command is a job. Its id is `j` followed by the first 20 hex digits of SHA-256(`access-job-v0` NUL client key NUL request id), so a client that lost its connection already knows it.

- A job must outlive the connection that started it.
- A job ends when its main process ends. Background children that still hold stdout must not delay the result.
- If stdin breaks off before its FIN, the server must stop the job with reason `stdin_aborted`. A cut-off import must not look like a finished one.
- On Unix, `timeout_ms` and signals apply to the process group. A timeout sends SIGTERM, then SIGKILL. On Windows, `INT` presses Ctrl-C if the job has a terminal, and any other signal ends the job object.
- The environment should match the user's login shell.
- A server must refuse arguments that Windows cannot pass to a batch file exactly (`unsafe_argument`).

A `pty` job has a screen on the host (section 8) unless `raw` is set.

### 7.2 Results

```json
{"job":"j0e7d…", "state":"exited", "exit_code":0, "duration_ms":3,
 "stdout":{"size":48211, "data":"…", "tail":"…", "omitted":[8190,40021]},
 "stderr":{"size":0, "data":""}}
```

- `state`: `running`, `exited`, `signaled` or `unknown`. The last means that the server restarted and lost the exit status. A server must not guess.
- `reason`: `timeout`, `killed`, `stdin_aborted`, `output_limit`, `abandoned` or `server_restarted`.
- `omitted`: the byte range left out, which `job.read` can fetch. Cuts fall between UTF-8 characters.
- `encoding`: `base64` if the output is not UTF-8.
- `replayed`: `true` if this id had already run.

### 7.3 Job operations

- `job.list`, `job.wait` (`job`, `wait_ms`, `head`, `tail`), `job.read` (`job`, `stream`, `offset`, `limit`) and `job.signal` (`job`, `signal`).
- `job.attach` (`job`, `offset_out`, `offset_err`) resumes live output at those offsets.
- `job.live` shows and drives a screen (section 8).
- `job.screen` (`job`, `settle_ms`, `wait_ms`) returns the screen as text, once it has been quiet for `settle_ms`.
- `job.input` (`job`, `input`, `keys`, `settle_ms`) types text, presses named keys such as `enter` or `ctrl-c`, and returns the screen that results.
- `job.image` (`job`, `image`) returns an image on the screen as PNG.

Except for observation below, a key sees only the jobs it started, unless its permissions are unrestricted. To type into a job, a key must also be allowed to start that job's `argv` now.

### 7.4 Read-only recovery from another machine

Hosts advertise `job.observe` in `info.features`. The worker keeps the process. A second client can check its status and bounded stdout and stderr without the first client being online.

- `job.share` takes `job`, `reader` (the other client’s canonical Ed25519 public key) and `ttl_ms` (1,000 through 86,400,000). Only the owner with `exec` or an unrestricted administrator can grant access. Each job has one observer. A new share replaces it. The response contains `job` and `expires_at` (Unix milliseconds on the host).
- `job.unshare` takes `job` and `reader` with the same ownership check. It revokes only the matching key and returns `job` and zero `expires_at`. Retrying either mutation with the same request ID returns the original result without changing the grant again.
- `job.observe` takes only `job` and returns an immediate, cleaned job result with bounded output and no argv or terminal title. Each request requires both host authorization for the `job.observe` capability and a live share to that authenticated key. A missing, revoked, expired or unshared job returns `no_such_job`. No key, token or command is needed in the handoff, only a host reference and job ID.
- An observer gains no list, arbitrary output ranges, control, file or execution permissions. Existing permissions remain in effect. Shares end when revoked, expired, superseded, the job is forgotten or the service restarts. Removing host authorization independently blocks requests. A share never restarts a process or restores a worker that has failed.

## 8. Live screens

SSH sends what a program wrote. `job.live` sends what the screen looks like. The host runs the terminal emulator, and each viewer receives the difference between the newest screen and the last one it confirmed. A program that repaints 60 times a second costs only what the viewer can use.

### 8.1 Joining

| Param | Meaning |
|---|---|
| `viewer` | Random name of this window. It stays the same across reconnects |
| `tag` | Non-zero 64-bit number that marks this attachment's frames |
| `start`, `start_id` | `exec` parameters and the request id under which they run at most once |
| `job` | Instead of `start`: a job to join |
| `size` | The viewer's window, as `pty` |
| `hist` | Next history line wanted, or -1 for recent ones |
| `from` | Input bytes that this viewer knows were typed |

The server answers `started` with the `job` and `input`, the number of this viewer's input bytes that it has accepted. The client resends from there. After a lost connection, the client sends the same `start_id`, `viewer` and offsets again, whether or not it ever saw an answer.

Several viewers may share a screen. The one who typed last sets its size.

### 8.2 Frames

The server sends each frame on its own one-way stream: the 8-byte big-endian `tag`, three varints, then the change (section 8.5).

- `seq`: the frame's number. It starts at 1 and grows.
- `base`: the frame that the change applies to. 0 means an empty 1 by 1 screen.
- `echo`: how many of the viewer's input bytes this screen reflects. The server counts a byte once the program had 50 ms to react to it.

A client shows the newest complete frame and ignores older ones. If a client no longer has the `base` of a newer frame, it must end the attachment and join again, because the server may go on building on that base. Because frames are independent streams, a lost packet delays only the frame it belonged to.

The server should send at most one frame per half round trip, keep few frames unconfirmed, and abandon a frame once it is probably lost and a newer one exists.

### 8.3 Confirming

The client confirms every frame it can use as a base: datagram kind 3 with the 8-byte tag and 8-byte `seq`, or a control frame `{"ack":seq}` where datagrams do not work. The server then encodes against that frame. A client keeps the states that the server may still refer to, within a limit.

### 8.4 The request stream

- Client to server: stdin frames, each starting with the 8-byte offset of its first byte. The server skips bytes that it already has and must end the attachment if bytes are missing. Every key therefore arrives exactly once, across any number of reconnects.
- A client that has waited too long for an answer (about two round trips and 100 ms) should probe: datagram kind 4 with the 8-byte tag, an 8-byte input offset, and the input from there that the server has not confirmed. It may repeat this every 50 ms. The server treats the input as above, except that it ignores a gap, answers with kind 2, and sends the newest screen again at once, because what it sent before is probably lost. Doing this ends an outage with the first packet that gets through, where QUIC's own timers, which double each time, can take seconds. The same input still goes over the request stream.
- History frames: the varint number of the first line, then a packed list of lines (section 8.5). These are the lines that left the top of the screen, so that a client can put them in its own scrollback. A server may skip lines that a slow link cannot keep up with.
- Events, which the program asked for (section 12.2): `clipboard` with `{"data": base64}`, `notify` with `{"text": …}` and `show` with `{"text": target}`. They arrive in order. A server may drop some when there are too many.
- `exit`: the result, and the `seq` of the final screen. The client should show that frame before it leaves.

### 8.5 Encoding

A varint is LEB128, as in Go's `encoding/binary`. Signed ones use zigzag. A string is a varint length and UTF-8 bytes.

Changes and line lists are packed: a byte 0 and the raw bytes, or a byte 1 and the bytes compressed with DEFLATE (RFC 1951).

A change holds, in order:

1. Width, height. Signed: cursor column, cursor row.
2. Modes, as a varint of bits. From bit 0: cursor hidden, alternate screen, application cursor keys, application keypad, bracketed paste, focus reports, mouse X10, mouse press and release, mouse drag, all mouse movement, SGR mouse encoding, reversed colors.
3. One byte for the cursor shape (as in DECSCUSR) and one for the kitty keyboard flags.
4. New bells and new history lines since the base.
5. One flag byte. Bit 0: a title string follows. Bit 1: an image list follows, as a count and, for each image, an id string and 11 signed varints: column, row, width and height in cells, source x, y, width and height, offset x and y, and layer.
6. Row operations until every row is covered. Each starts with the varint `n << 2 | op`.

| op | Meaning |
|---|---|
| 0 | `n` rows equal the base rows in the same place |
| 1 | `n` rows equal the base rows starting at the varint that follows |
| 2 | One row, given as changes to the base row in the same place |

If the size changed, the base is a blank screen of the new size. A blank cell is a space in the default style. A changed row is a varint count of runs. Each run is the varint `skip << 2 | kind`, a style, and its content:

| kind | Content |
|---|---|
| 0 | String of characters that each fill one cell |
| 1 | Varint count, then a string of the one character to repeat |
| 2 | Varint width (1 or 2), then a string with one grapheme |

`skip` counts cells from the end of the previous run. A character of width 2 also fills the cell to its right. If the runs of a row leave only one half of such a character, that cell becomes a space in the same style.

A style is a varint index. An index equal to the number of styles seen so far in this message defines a new one: foreground, background, underline color, attributes and a link string. A color is 0 for the default, `1 << 24 | index`, or `2 << 24 | rgb`. The low byte of the attributes holds bold, faint, italic, blink, fast blink, reverse, hidden and strikethrough, from bit 0. The next byte is the underline style: none, single, double, curly, dotted, dashed.

A list of lines is a count, then for each line its byte length and content: a varint width and the row encoded against blanks. Style numbers start again at 0 in every line.

The folder [conformance](conformance) holds test vectors and a second decoder in Python.

### 8.6 Limits

The host is not trusted with the viewer's terminal or memory. A decoder must refuse:

- screens over 1000 cells on a side or 250,000 cells in total
- history frames over 8192 lines or 200,000 cells
- cell text over 64 bytes, links over 2 KiB, titles over 1 KiB, image ids over 128 bytes, more than 256 images
- messages that inflate to more than 48 MiB
- **any string that is not valid UTF-8 or contains a character below U+0020 or from U+007F to U+009F**

The last rule means that a host can change the cells of a viewer's terminal and nothing else. It cannot send escape sequences.

### 8.7 Predicted typing

A client may show typed characters before the host confirms them. It should do so only while predictions come true, mark or withhold them where a program may not echo (such as a password prompt), and remove any that a frame with a sufficient `echo` contradicts.

## 9. Tunnels

`tcp` (`conn`, `addr`, `recv`, `from`) connects to `addr` from the host. `conn` is a random name chosen by the client. The server answers `open`, and then both sides send the same frames:

- Data: the 8-byte offset of the first byte, then bytes. No bytes means the end of that direction, which counts as one more byte.
- Ack: the 8-byte count of bytes received.

Each side keeps what the other has not confirmed. After a lost connection, the client sends a new `tcp` request with the same `conn`, and both continue at `recv`. The programs at the two ends do not notice. A server should hold a tunnel without a client for some minutes. Once a tunnel was open, the client must leave out `addr` when it resumes. If the server no longer has the connection, it must answer `no_such_conn` and must not dial again.

An `error` event reports that one end's connection broke. What that end sent before it broke must still be delivered.

- `tcp.listen` (`listen`, `addr`) listens on the host. The server sends `listening`, then an `incoming` event with a `conn` for each connection, which the client picks up with `tcp`.
- `tcp.ports` lists the TCP ports that the user's programs serve.

## 10. Files

Paths are absolute or start with `~/`.

- `fs.read` (`path`, `offset`, `limit`): a result, then exactly `length` bytes. Files up to 32 MiB include a `sha256` of the whole file.
  - Optional `snapshot`: send `"new"` to keep that read for paging. The result includes an opaque `snapshot` string. Pass it on each subsequent read of the same path to read the same bytes and digest, even if the file is edited in place. A new snapshot of a file larger than 32 MiB fails with `too_large`.
  - Each page requires current read access with the same client key and the same file. A missing, expired, replaced or evicted snapshot must fail instead of switching versions. On `snapshot_unavailable`, discard earlier pages before restarting. The reference host retains at most 32 snapshots and 64 MiB of file data for up to one minute. Restarting the host drops them.
  - Omitting `snapshot` keeps the ordinary fresh read. Older hosts reject the new parameter with `bad_request`.
- `fs.write` (`path`, `size`, `sha256`, `if_match`, `mode`, `mkdirs`, `mtime`): replaces the file atomically after checking the body against `size`, and against `sha256` if it is given. The result always holds the `sha256` of what was written. `if_match` is the expected current hash, or `absent`. `mtime`, in Unix milliseconds, is the time to give the file. A request with `mtime` is part of a copy that can be repeated, so the server does not need to flush each file to disk.
- `fs.edit` (`path`, `old`, `new`, `all`, `if_match`): replaces exact text. It fails if `old` is missing, or occurs more than once without `all`.
- `fs.mkdir` (`path`): makes a folder and those above it. An existing folder is no error.
- `fs.stat` (`path`): describes a file without following a link.
- `fs.list` (`path`, `offset`, `limit`): the entries of a folder in the order of their names, each with `name`, `kind`, `size`, `mtime` and the permission bits as `mode`. `more` counts the entries that did not fit. Ask for those with a higher `offset`.

To copy a folder, a client lists the target, skips every file whose size and time already match, and sends the others as separate requests at the same time. That needs no operation of its own.

`info` describes the host and what the calling key may do. It may also say how else to reach the host: `at` is its address and port on its own network, and `relay` is the address of the relay it is connected to (section 14). The answer to `pair` has the same two fields. The host proved its key, so a client may save both, but it must keep checking that key on every way.

A host may also return `features` and `limits` in `info`. The feature names `exec.stdin_tag` and `fs.read.snapshot` advertise support for those optional parameters. The feature names `capacity` and `job.observe` advertise worker capacity and read-only handoffs respectively. Feature names grant no permissions. The limits are `max_running` (jobs per host), `job_retention_ms` (minimum after completion), `snapshot_bytes` (maximum for one file) and `snapshot_ttl_ms` (maximum age). Earlier hosts omit these fields.

### Capacity for new jobs

`capacity` takes an empty object and returns one observation. Only an unrestricted key may request it. It neither reserves a slot nor starts a job. Older hosts return `unknown_op`. A host supporting this operation includes `capacity` in `info.features`.

The required fields are `os` and `arch` as in `info`, `cpus` (logical CPUs available to the server), `running_jobs` (including launches in progress) and `max_jobs` (the current limit for this server). Optional fields are `load_1m` (one-minute load average), `memory_available_mib` (estimated headroom, possibly constrained by a cgroup) and `memory_pressure` (`normal`, `warning` or `critical`). A missing measurement is unknown. A host may be busy by the time a request arrives.

The reference server accepts a lower job limit from 1 through 256, with 256 as the default. At the limit, an unseen launch returns `too_many_jobs` with `executed=no` and `retry=same_id`. A repeat of a retained launch still returns its original job. Reading, stopping and attaching to existing jobs need no free slots.

## 11. Access

The server lists trusted keys, each with a permission set:

```json
{"ops":["exec","fs.read","net"], "exec":[["git","status"],["uptime","$"]],
 "paths":["/srv/app"], "net":["localhost:3000","db.internal:*"]}
```

- `ops`: `*`, `exec`, `job.observe`, `fs.read`, `fs.write`, `net`. An empty list permits nothing.
- `exec`: allowed argument prefixes. A final `$` requires an exact match. A key with exec rules must not set `env`.
- `paths`: roots for file operations and `cwd`. The server must enforce them when opening the file, including through symlinks.
- `net`: addresses that tunnels may reach, compared as written. `*` matches any host or port. A key with `net` rules must not listen, and `tcp.ports` shows it only the ports it can reach.

The server must check permissions on every request. It must also check again, at least every few seconds, for each open `job.live`, `job.attach`, `tcp` and `tcp.listen`, and end those that are no longer allowed. Removing a key then also closes the terminals it has open. Jobs that it started keep running.

**Exec rules are a guard rail, not a sandbox.** Many programs can run other programs or write files. To contain hostile code, use a separate user, container or VM.

### 11.1 Grants

A key marked `delegate` may lend access: `base64url(payload) "." base64url(signature)`.

```json
{"v":0, "iss":"<lender>", "sub":"<borrower>", "aud":"<host key>", "exp":1798514371, "caps":{…}}
```

The signature is Ed25519 over `access-grant-v0`, a newline, then the payload bytes. The server must check the signature, that `sub` is the connected key, that `aud` is itself, and `exp`. Both the lender's and the grant's permissions must allow each action. A borrower cannot lend further. Removing the lender ends its grants.

### 11.2 Devices of the same owner

On a network that proves which device has which address, such as a tailnet, a server may let in all devices of its owner without listing their keys first.

1. A device with an unknown key sends any request. The server answers with the error `join`.
2. The client listens on a TCP port of the address that it uses towards the server and sends the operation `join` with `{"port": N}`.
3. The server waits until the TLS handshake is complete, since early data does not prove an address. It then connects to that address and port with TLS, presents its own key, and checks that the other side has the key from the request. This step matters: programs in containers and networks behind a device share its address, but cannot be reached there.
4. The server saves the key together with the device's addresses. It accepts the key from those addresses only, and only while the rule that let it in exists. The client then repeats its first request.

The server must refuse its own address, because other users of the same machine have it too. It must refuse devices that are shared by another account or have no owner. A key or device that the owner removed must not be able to join again. If the call back fails, the error is `join_failed`.

### 11.3 Pairing

Two machines that share nothing yet can be introduced with a short code that a person carries from one to the other. No key has to be copied or compared.

1. The host makes a code of 8 random characters from `23456789ABCDEFGHJKLMNPQRSTUVWXYZ` and shows it as `XXXX-XXXX`. It is good for one client, for at most 10 minutes and for at most 5 wrong tries. Both sides accept small letters, spaces and hyphens in it, and compute with the 8 capital letters and digits. Anything else is a typing error, which the client should report without using up a try.
2. The client connects without knowing the host's key. It must not send early data or use a session ticket. Once the handshake is complete, both sides compute, for this connection only:

   - `salt`: 32 bytes from the TLS exporter with the label `EXPORTER-access-pair` and an empty context
   - `k`: Argon2id of the code with this salt, 3 passes, 64 MiB, 4 lanes, 32 bytes (RFC 9106, second recommended option)
   - `proof(who)`: HMAC-SHA256 with key `k` over `access pair `, `who`, a newline, the host's key, a newline and the client's key, with keys written as in section 3

3. The client sends the operation `pair` with `{"proof": …, "name": "laptop"}`, where `proof` is `proof("client")` in unpadded base64url. Another connection has another proof, so each attempt uses a new `id`.
4. The host checks the proof. It then saves the client's key with the permissions that its owner chose, uses up the code, and answers `{"proof": …, "name": "robot"}` with `proof("host")`.
5. The client must check that proof before it saves the host's key.

The code is weak, so the design leaves no time to guess it. The salt depends on the connection, so nothing can be prepared, and someone in the middle has two connections with two different salts and cannot pass a proof along. Whoever receives a client's proof can test guesses against it, at 64 MiB each, but a found code is worth nothing after 10 minutes or once it was used.

- The host must compute one proof at a time, and none while no code is open.
- The answer may get lost. Until the code expires, the host must therefore accept it again from the key that used it, and from no other.
- A host with an open code adds `"pairing": true` to its answers in section 2.4.
- Errors are `not_pairing` when no code is open and `pair_failed` when the code is wrong.
- If the host is connected to a relay, 4 more characters may follow the code, as in `XXXX-XXXX-XXXX`. They come from the relay, which knows the host by them. They must not enter the computation, and the client must not tell the relay any of the first eight.

## 12. Security notes

### 12.1 For servers

- Session tickets on the client allow connecting without the private key for up to 7 days, so they need the same protection as the key. Removing the key on the server still stops them.
- A request refused with `retry: same_id` was not recorded. If its packets were captured, a replay within 5 minutes could still run it once.
- The server should log each request before acting on it, and limit how much strangers can make it log. Arguments are logged as sent, so secrets belong in stdin or files.
- A server should limit unfinished handshakes, clients that it has not let in yet, jobs, viewers and tunnels, in total and per key or address. With QUIC, a handshake already costs memory after its first packet, and that packet may come from a forged address.
- `if_match` protects against other Access clients. A local program can still write between the check and the rename.

### 12.2 For clients

A program on the host can ask for the viewer's attention. The host may be hostile, so these requests are only requests.

- `show` names a file or a link that a program wants opened on the viewer's machine. The program writes `ESC ] 7422 ; show ; TOKEN ; TARGET BEL` to its terminal, with the token from its `ACCESS_SHOW` variable, so that printed text alone cannot trigger it. A client must ask before opening anything, unless the user trusts that host. It must not execute what it opens. It should display HTML in a sandbox without access to local files.
- A link to a port on the host is reached through a tunnel from a different local port, so that a host cannot pose as another local service. The exception is a login page that returns to a fixed port. A client must ask before that one even for a trusted host.
- `notify` text should carry the host's name.
- `clipboard` can set the viewer's clipboard. A client must not let the host read it.

### 12.3 For relays

A relay (section 14) is not trusted with anything but delivery. It learns which host keys are connected, the network addresses of both ends, and when and how much they send. It sees no client keys, because a client shows it a key made for that one connection.

- A relay can refuse service or slow it down. It cannot read or change anything, or pose as either end, since the connection inside is an ordinary Access connection with its own keys.
- It must forward only between the two ends of a channel, and only packets that come from those ends. Otherwise it could be used to send traffic to others.
- It must not tell a client where a host is until the host asks for that.
- A client that has not finished the handshake with the relay may have forged its address. Until then, the relay must send it at most three times as many bytes from a channel as it received there.
- It should limit machines, connections and requests per address, and the rate of each channel. IPv6 addresses should be counted by /64 and again by /48, because one customer may have that many.
- Anyone can open channels to a host whose key they know. The relay should keep places for other clients, and should not count the clients that the host accepted against the strangers.
- A host that also answers on a port of its own must use another stateless reset key for its connections through the relay. Otherwise one port can be made to write resets for the other. The same is true for a relay with several ports.
- A host should accept only one connection on each channel, since the relay limits channels and not connections.

## 13. Not in this version

Switching between user accounts, directory sync, UDP tunnels, X11 forwarding, SCP and SFTP compatibility, passwords, certificates issued by an authority, and hardware-backed keys.

## 14. Relays

Two machines behind routers cannot call each other. Both can call a relay, which passes packets between them, and with its help they often find a direct way after all. A relay has an identity and an address like a host, `access://<base64url key>@<host>:<port>`, and a client must check its key in the same way.

### 14.1 Talking to a relay

The ALPN name is `access-relay/0`. QUIC and TCP work as in section 2, and requests and events as in sections 4 to 6, without an `id`.

| Operation | Sent by | Parameters | Answer |
|---|---|---|---|
| `relay.host` | a host | none | `result`, then the stream stays open for `meet` and `end` events. It ends when the host is no longer registered |
| `relay.status` | a host | none | `{"online": true}` if its key is registered |
| `relay.plate` | a host | none | `{"plate": "R4FW"}`, good for 10 minutes (section 11.3) |
| `relay.find` | a client | `{"plate": "R4FW"}` | `{"key": "ed25519:…"}`, or `no_such_code` |
| `relay.connect` | a client | `{"key": "ed25519:…", "channel": "<16 hex digits>"}` | `result`, then the stream stays open for `meet` events. Closing it closes the channel |
| `relay.meet` | a host | `{"channel": "…"}` | `result`, and a `meet` event to both ends if a direct way is possible |

- A host proves with its TLS certificate that it has the key that it registers. A second registration of the same key replaces the first.
- A host may ask for a plate over QUIC and TCP at once. A relay should answer with the same plate if the same host asks again within 10 seconds. After that, a new plate replaces the old one.
- A client should use a new key for every connection to a relay.
- Messages are at most 4 KiB. A relay may limit how many requests run at once on a connection, to no fewer than 12.
- The client chooses the channel number at random. It may send packets right behind the request, without waiting for the answer, and both may be early data. A relay may leave all but the first request waiting until the handshake is complete. The relay should keep packets for an unknown channel for up to a second.
- Errors are `offline` if the host is not registered, and `starting` if the relay was only just started, so that the host may not have noticed yet. A client should try again after `starting`. `too_many` means that a limit was reached, and is worth another try a little later.
- When a channel closes, the relay sends the host an `end` event with `{"channel": "…"}`. The host can then forget the client, unless the two have found a direct way.
- A host may refuse a key at the relay that it accepts on its own network, for instance because a tailnet let it in. A client that knows an address of the host should try that before it reports `unauthorized` or `join`.

### 14.2 Packets

Channel traffic is not inside the QUIC connection with the relay. It uses the same UDP ports, and starts with a byte that QUIC never starts with. Where UDP is blocked, the same packets travel as datagrams on the TCP connection (section 2.2).

| First byte | Then | Meaning |
|---|---|---|
| `02` | channel (8 bytes), a QUIC packet | client to relay to host |
| `03` | channel (8 bytes), a QUIC packet | host to relay to client |
| `04` | pair id (8 bytes), a QUIC packet | straight from one end to the other |
| `05` | pair id (8 bytes), kind (1 byte), nonce (8 bytes), tag (16 bytes) | a knock. Kind 0 asks and kind 1 answers |

The QUIC packets belong to an ordinary Access connection between client and host. Both ends give that connection one peer address that does not change, whichever way its packets take. The relay drops what it may not forward, and packets beyond a rate limit, as any network does.

### 14.3 Finding the direct way

A host must send `relay.meet` once it has accepted a request on a channel. Before that it does not know the client, and nobody else should learn its address. A relay closes a channel that the host has not accepted in this way within 15 seconds.

The relay then sends both ends a `meet` event with `{"channel": "…", "pair": "<16 hex digits>", "secret": "<32 bytes in base64>", "addr": "<address and port of the other end>"}`. The address is the one that the relay sees.

1. Both ends start to knock at that address, about every 100 ms for 3 seconds, and every 10 seconds after that. Since both send, each router takes the other's packets for answers.
2. The tag is the first 16 bytes of HMAC-SHA256 with the secret, over `access knock host` or `access knock client`, depending on the sender, a newline, and the knock up to the tag. Knocks with a wrong tag are ignored.
3. A question is answered with the same nonce. An end may use a way once it got an answer from there to a question of its own.
4. While it uses that way, it keeps asking, at least every 15 seconds. After a second without an answer it should send packets both ways, and after 5 seconds only through the relay again.

A direct way continues to work if the relay goes away.
