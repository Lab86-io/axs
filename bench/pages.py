"""Compare two local builds over loopback. One reused MCP session per build."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from contextlib import contextmanager
from time import perf_counter_ns


@contextmanager
def host(binary):
    with tempfile.TemporaryDirectory() as home:
        def env(name):
            return dict(os.environ, HOME=home, ACCESS_HOME=str(Path(home) / name),
                        ACCESS_RELAY="off", ACCESS_AGENT="", ACCESS_GRANT="",
                        AXS_HOME=str(Path(home) / name), AXS_RELAY="off", AXS_AGENT="", AXS_GRANT="")

        def cli(name, *args):
            return subprocess.check_output([binary, *args], env=env(name), text=True, timeout=10).strip()

        legacy = cli("client", "version").startswith("axs/")
        cli("host", "authorize", cli("client", "id"), "--ttl", "10m")
        with subprocess.Popen([binary, "serve", "--quiet", "--listen", "127.0.0.1:0"],
                              env=env("host"), stdout=subprocess.PIPE, text=True) as server:
            try:
                cli("client", "host", "add", "trial", server.stdout.readline().strip())
                with subprocess.Popen([binary, "mcp"], env=env("client"), stdin=subprocess.PIPE,
                                      stdout=subprocess.PIPE, text=True) as mcp:
                    def call(name, args):
                        if legacy:
                            name = name.replace("access_", "axs_", 1)
                        request = dict(jsonrpc="2.0", id=1, method="tools/call",
                                       params=dict(name=name, arguments=dict(host="trial", **args)))
                        print(json.dumps(request), file=mcp.stdin, flush=True)
                        reply = json.loads(mcp.stdout.readline())["result"]
                        result = json.loads(reply["content"][0]["text"])
                        if reply["isError"]:
                            raise RuntimeError(result)
                        return result

                    call("access_info", {})
                    yield call
            finally:
                server.terminate()


def scan(call, path, text, digest, pinned, single):
    token = "new"
    page = 64 << 10
    count = 0
    start = perf_counter_ns()
    for offset in range(0, len(text), page):
        args = dict(path=str(path), offset=offset, limit=page)
        if pinned:
            args["snapshot"] = token
        result = call("access_read", args)
        if pinned:
            received = result.get("snapshot")
            if not received or received == "new" or (token != "new" and received != token):
                raise ValueError("missing or changed snapshot")
            token = received
        if (result["content"] != text[offset:offset + page] or result["size"] != len(text)
                or result["sha256"] != digest or result["offset"] != offset
                or result["length"] != page or result["eof"] != (offset + page == len(text))):
            raise ValueError("incorrect page")
        count += 1
        if single:
            break
    return dict(requests=count, elapsed_us=(perf_counter_ns() - start) // 1000)


def main(baseline):
    with tempfile.TemporaryDirectory() as folder:
        root = Path(folder).resolve()
        candidate = root / "access"
        subprocess.run(["go", "build", "-o", candidate, "./cmd/access"], check=True)
        with host(baseline) as old, host(candidate) as new:
            cases = [("baseline", old, False), ("candidate", new, False), ("snapshot", new, True)]
            for mib in (1, 8, 32):
                text = "".join(f"{i:08x}" + "x" * 1016 for i in range(mib * 1024))
                path = root / str(mib)
                path.write_text(text, encoding="ascii")
                digest = hashlib.sha256(text.encode("ascii")).hexdigest()
                for i in range(3):  # Rotate the order to spread out the cost of warmup.
                    for mode, call, pinned in cases[i:] + cases[:i]:
                        for single in (True, False):
                            stats = scan(call, path, text, digest, pinned, single)
                            print(json.dumps(dict(round=i + 1, mib=mib, mode=mode, **stats)), flush=True)


if __name__ == "__main__":
    main(sys.argv[1])
