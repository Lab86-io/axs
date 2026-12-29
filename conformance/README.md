# Test vectors for the screen encoding

`screen.json` holds 96 frames from four terminal sessions and 83 lines of history, as described in section 8.5 of [SPEC.md](../SPEC.md). `decode.py` decodes and checks them with only the Python standard library:

```sh
python3 conformance/decode.py
```

Each frame has:

- `base`: the frame of the same session that `change` applies to. 0 is an empty 1 by 1 screen.
- `change`: the packed change in hex, without the tag and the three numbers in front of it.
- `cursor`, `title`, `modes` and `text`: the screen that should result. `text` drops spaces at the end of rows.
- `cells`: the SHA-256 of every cell in reading order, each written as `width|text|foreground|background|underline|attributes|link` and a newline. The right half of a wide character has width 0 and no text.

`history` holds packed lists of lines with the same `text` and `cells`.

After changing the encoding on purpose, write new vectors with `go test ./internal/screen -run TestVectors -update`.
