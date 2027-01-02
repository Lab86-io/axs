"""One comparison of ssh, mosh and access. See run.sh."""
import json, os, pty, random, re, select, shlex, statistics, subprocess, sys, threading, time

os.environ.update(LC_ALL="C.UTF-8", TERM="xterm-256color", HOME="/root", SHELL="/bin/ash")
SSH = ["ssh", "-o", "StrictHostKeyChecking=accept-new", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR"]
HOST = "root@127.0.0.1"
CM = SSH + ["-o", "ControlMaster=auto", "-o", "ControlPath=/tmp/cm", "-o", "ControlPersist=600", HOST]


def sh(cmd, **k):
    return subprocess.run(cmd, shell=True, check=True, capture_output=True, text=True, **k).stdout


def net(*rules):
    sh("tc qdisc replace dev lo root netem limit 100000 " + " ".join(rules))


def setup():
    sh("ip link set lo mtu 1500; ssh-keygen -A; ssh-keygen -q -t ed25519 -N '' -f /root/.ssh/id_ed25519;"
       "cp /root/.ssh/id_ed25519.pub /root/.ssh/authorized_keys; passwd -d root; $(which sshd) -o PermitRootLogin=yes;"
       "access authorize $(access id)")
    subprocess.Popen("access serve --quiet > /tmp/access.out 2>&1", shell=True)
    time.sleep(0.5)
    sh("access host add h $(sed s/@.*:/@127.0.0.1:/ /tmp/access.out | head -1)")
    sh(" ".join(SSH) + f" {HOST} true")  # records the host key


class Term:
    """A client program on a pseudo-terminal, with timestamped output."""

    def __init__(self, tool, remote, rows=40, cols=120):
        argv = {"ssh": SSH + ["-t", HOST, remote], "access": ["access", "shell", "h", "--", "sh", "-c", remote],
                "mosh": ["mosh", "--ssh=" + " ".join(SSH), HOST, "--", "sh", "-c", remote]}[tool]
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.execvp(argv[0], argv)
        import fcntl, struct, termios
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
        self.log = []
        threading.Thread(target=self.read, daemon=True).start()

    def read(self):
        while True:
            try:
                b = os.read(self.fd, 1 << 16)
            except OSError:
                return
            self.log.append((time.monotonic(), b))

    def type(self, s):
        os.write(self.fd, s.encode())
        return time.monotonic()

    def seen(self, text, since=0, limit=60):
        """When text first appears on the terminal after since, ignoring escape codes."""
        end = time.monotonic() + limit
        while time.monotonic() < end:
            got = b""
            for t, b in list(self.log):
                if t >= since:
                    got += b
                    if text[-1].encode() in b and text in re.sub(r"\x1b(\[[0-9;?<>=]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[()][A-Z0-9]|[=>78cDEHM])", "", got.decode("utf-8", "replace")):
                        return t
            time.sleep(0.002)
        return None

    def close(self):
        os.close(self.fd)
        time.sleep(0.2)


def ms(xs):
    return round(statistics.median(xs) * 1000)


def start():
    """Whole commands, from launch to exit, at a 100 ms round trip."""
    net("delay 50ms")

    def timed(argv, n=1):
        t = time.monotonic()
        for p in [subprocess.Popen(argv, stdout=subprocess.DEVNULL) for _ in range(n)]:
            assert p.wait() == 0
        return time.monotonic() - t

    access = ["access", "run", "h", "--", "true"]
    out = {"ssh": ms([timed(SSH + [HOST, "true"]) for _ in range(7)])}
    timed(CM + ["true"])
    out["ssh_reused"] = ms([timed(CM + ["true"]) for _ in range(7)])
    first = []
    for _ in range(7):
        sh("rm -rf /root/.access/sessions")
        first.append(timed(access))
    out["access_first"] = ms(first)
    timed(access)
    out["access"] = ms([timed(access) for _ in range(7)])
    out["ssh_reused_8"] = ms([timed(CM + ["true"], 8) for _ in range(3)])
    out["access_8"] = ms([timed(access, 8) for _ in range(3)])
    return {"start_100ms": out}


def typing(loss):
    """How long a typed letter takes to show, typing seven keys a second."""
    out = {}
    for tool in ("ssh", "mosh", "access"):
        net("delay 50ms", f"loss {loss}%")
        t = Term(tool, "PS1='# ' exec sh")
        assert t.seen("#", limit=30)
        waits = []
        for _ in range(2):
            keys = list("abcdefghijklmnopqrstuvwxyz0123456789")
            random.shuffle(keys)
            t.type("X")  # all three get one key to settle on
            time.sleep(1)
            sent = []
            for k in keys:
                sent.append((k, t.type(k)))
                time.sleep(random.uniform(0.1, 0.18))
            time.sleep(1.5)
            waits += [(t.seen(k, at, 10) or at + 10) - at for k, at in sent]
            t.type("\x15")
            time.sleep(0.5)
        each = [round(w * 1000) for w in waits]
        waits.sort()
        out[tool] = {"median_ms": ms(waits), "p95_ms": round(waits[int(len(waits) * 0.95)] * 1000), "worst_ms": round(waits[-1] * 1000), "each_ms": each}
        t.close()
    return {f"type_100ms_loss{loss}": out}


REDRAW = r'''
import sys, time
w = sys.stdout.write
t0 = time.time(); n = 0
while time.time() - t0 < 14:
    if n: w("\x1b[2K" + "\x1b[1A\x1b[2K" * 11 + "\x1b[G")
    for i in range(9): w(f"\x1b[38;5;{240+i}m  {i+101}\x1b[39m \x1b[32m+ const value{i} = await load(`item-{i}`, options)\x1b[39m\n")
    w(f"\n\x1b[38;5;174m{'-\\|/'[n%4]} Working\x1b[39m \x1b[2m({int(time.time()-t0)}s, esc to interrupt)\x1b[22m\n\x1b[2m> \x1b[22m")
    sys.stdout.flush(); n += 1; time.sleep(.1)
'''


def redraw():
    """Bytes on the wire for an app that erases and rewrites 12 lines ten times a second."""
    net("delay 50ms")
    open("/tmp/redraw.py", "w").write(REDRAW)
    count = lambda: int(re.search(r"lo:(.*)", open("/proc/net/dev").read())[1].split()[0])
    out = {}
    for tool in ("ssh", "mosh", "access"):
        t = Term(tool, "python3 /tmp/redraw.py")
        assert t.seen("Working", limit=30)
        time.sleep(1)
        a = count()
        time.sleep(10)
        out[tool] = round((count() - a) / 10 / 1000, 1)
        t.close()
        time.sleep(4)
    return {"redraw_kB_per_s": out}


def outage(seconds, _=0):
    """The network vanishes, then returns. How long until the remote program answers a key typed meanwhile?"""
    # The answers are characters that no client's own messages contain.
    prog = "stty raw -echo; exec python3 -uc \"import os\nos.write(1,b'ready')\nwhile 1: os.write(1, os.read(0,1).translate(bytes.maketrans(b'abcxyz', b'=+*@%&')))\""
    out = {}
    reps = 3 if seconds < 10 else 1
    jobs = {}
    for tool in ("ssh", "mosh", "access"):
        net("delay 25ms")
        jobs[tool] = Term(tool, prog)
        assert jobs[tool].seen("ready", limit=30)
    waits = {k: [] for k in jobs}
    for r in range(reps):
        for t in jobs.values():
            assert t.seen("=+*"[r], t.type("abc"[r]))
        time.sleep(1.5)
        net("loss 100%")
        time.sleep(seconds / 2)
        sent = {k: t.type("xyz"[r]) for k, t in jobs.items()}
        time.sleep(seconds / 2)
        net("delay 25ms")
        back = time.monotonic()
        for k, t in jobs.items():
            waits[k].append((t.seen("@%&"[r], sent[k], 60) or back + 60) - back)
    return {f"outage_{seconds}s_recovery_ms": waits}  # run.sh takes the median over all containers


def stop():
    """A program floods the terminal over a 10 Mbit/s link. How long after Ctrl-C does it look stopped?"""
    net("delay 25ms", "rate 10mbit")
    open("/tmp/flood.py", "w").write("import time\nn = 0\ntry:\n  while 1:\n    n += 1; print(n)\n"
                                     "except KeyboardInterrupt:\n  print('\\nSTOPPED', flush=True); time.sleep(2)\n")
    out = {}
    for tool in ("ssh", "mosh", "access"):
        waits = []
        for _ in range(3):
            t = Term(tool, "exec python3 /tmp/flood.py")
            assert t.seen("1", limit=30)
            time.sleep(2.5)
            at = t.type("\x03")
            waits.append((t.seen("STOPPED", at, 30) or at + 30) - at)
            t.close()
            subprocess.run("pkill -f flood.py; pkill mosh-server", shell=True)
        out[tool] = ms(waits)
    return {"ctrl_c_flood_ms": out}


def bulk(loss):
    """Download a file of 150 MB at a 100 ms round trip over a 200 Mbit/s link, for at most 20 seconds. Mbit/s, start included."""
    sh("head -c 157286400 /dev/zero > /tmp/file")
    net("delay 50ms", "rate 200mbit", f"loss {loss}%" if loss else "")
    out = {}
    for tool, argv in {"ssh": SSH + [HOST, "cat /tmp/file"], "access": ["access", "run", "h", "--", "cat", "/tmp/file"]}.items():
        p, t, n = subprocess.Popen(argv, stdout=subprocess.PIPE), time.monotonic(), 0
        while time.monotonic() - t < 20:
            if select.select([p.stdout], [], [], 0.1)[0]:
                b = os.read(p.stdout.fileno(), 1 << 20)
                if not b:
                    assert n == 157286400
                    break
                n += len(b)
        out[tool] = round(n * 8 / 1e6 / (time.monotonic() - t), 1)
        p.kill()
        time.sleep(1)
    return {f"download_loss{loss}_mbit_per_s": out}


def lan():
    """Download 600 MB over a link that is faster than the programs, at a 0.5 ms round trip. Mbit/s, start included."""
    sh("head -c 629145600 /dev/urandom > /root/big")
    net("delay 0.25ms")
    out = {}
    for tool, argv in {"ssh": SSH + [HOST, "cat /root/big"], "access": ["access", "read", "h", "/root/big"], "access_run": ["access", "run", "h", "--", "cat", "/root/big"]}.items():
        xs = []
        for _ in range(3):
            t = time.monotonic()
            subprocess.run(argv, stdout=subprocess.DEVNULL, check=True)
            xs.append(time.monotonic() - t)
        out[tool] = round(629.1456 * 8 / statistics.median(xs))
    return {"download_fast_link_mbit_per_s": out}


def files():
    """Copy a folder of 2,000 files of 1 to 8 KiB at a 100 ms round trip over a 200 Mbit/s link, then again with nothing changed. Seconds, median of 3."""
    for i in range(2000):
        d = f"/root/src/d{i % 40}"
        os.makedirs(d, exist_ok=True)
        with open(f"{d}/f{i}", "wb") as f:
            f.write(os.urandom(random.randint(1024, 8192)))
    net("delay 50ms", "rate 200mbit")
    out = {}
    for tool, cmd in {
        "rsync": f"rsync -a -e '{shlex.join(SSH)}' /root/src/ {HOST}:/root/dst/",
        "tar_ssh": f"tar -C /root/src -cf - . | {shlex.join(SSH + [HOST])} 'mkdir -p dst && tar -C dst -xf -'",
        "access": "access cp -q /root/src/ h:/root/dst",
    }.items():
        for name in [tool, tool + "_again"]:
            xs = []
            for _ in range(3):
                if name == tool:
                    sh("rm -rf /root/dst")
                t = time.monotonic()
                sh(cmd)
                xs.append(time.monotonic() - t)
                sh("diff -r /root/src /root/dst")
            if name != "tar_ssh_again":  # tar does not know what is there already
                out[name] = round(statistics.median(xs), 2)
    return {"copy_2000_files_s": out}


BUILD = r"""
import sys, time
w, t0, n = sys.stdout.write, time.time(), 0
parts = ["parser", "planner", "camera driver", "motor control", "telemetry"]
while True:
    t = time.time() - t0
    done = min(1, t / 20)
    if n: w("\x1b[7A")
    w(f"\x1b[2K\x1b[1mBuilding the robot\x1b[0m  {t:4.1f} s\n\x1b[2K\n")
    for i, p in enumerate(parts):
        x = min(1, max(0, done * len(parts) - i))
        bar = "\x1b[32m" + "\u2588" * round(x * 24) + "\x1b[90m" + "\u2591" * (24 - round(x * 24)) + "\x1b[0m"
        w(f"\x1b[2K{p:14}{bar} {'done' if x == 1 else chr(0x2807 + n % 4 * 8) if x else ''}\n")
    sys.stdout.flush(); n += 1
    if done == 1: break
    time.sleep(.1)
"""


def record():
    """ssh and access side by side on one bad link that vanishes for 6 seconds. For bench/replay."""
    import socket, struct
    cols, rows, bad, lost = 58, 13, ("delay 60ms 12ms", "loss 5%"), (10.0, 16.0)
    open("/usr/local/bin/build", "w").write("#!/usr/bin/env python3\n" + BUILD.lstrip())
    os.chmod("/usr/local/bin/build", 0o755)
    echo = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    echo.bind(("127.0.0.1", 9))

    def reflect():
        while True:
            b, a = echo.recvfrom(64)
            echo.sendto(b, a)

    pings, probe = [], socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    threading.Thread(target=reflect, daemon=True).start()
    net(*bad)
    terms = {k: Term(k, "PS1='robot:~$ ' exec sh", rows, cols) for k in ("ssh", "access")}
    for t in terms.values():
        assert t.seen("robot", limit=30)
    time.sleep(2)
    keys, at = [], 1.0
    for c in 'echo "one bar of signal"\r':
        keys.append((at, c))
        at += 0.35 if c == "\r" else random.uniform(0.07, 0.15)
    at += 1
    for c in "build\r":
        keys.append((at, c))
        at += random.uniform(0.07, 0.15)
    todo = keys + [(lost[0], None), (lost[1], "")] + [(i / 2, i) for i in range(1, 64)]
    t0 = time.monotonic()

    def listen():
        while True:
            i, sent = struct.unpack("id", probe.recv(64))
            pings.append((i / 2, round((time.monotonic() - sent) * 1000)))

    probe.sendto(b"", ("127.0.0.1", 9))
    probe.recv(64) if select.select([probe], [], [], 1)[0] else None
    threading.Thread(target=listen, daemon=True).start()
    for at, what in sorted(todo, key=lambda x: x[0]):
        time.sleep(max(0, t0 + at - time.monotonic()))
        if what is None:
            net("loss 100%")
        elif what == "":
            net(*bad)
        elif type(what) is int:
            probe.sendto(struct.pack("id", what, time.monotonic()), ("127.0.0.1", 9))
        else:
            for t in terms.values():
                t.type(what)
    time.sleep(1)
    out = {k: [(round(max(0, at - t0), 3), b.hex()) for at, b in t.log] for k, t in terms.items()}
    back = {k: next(at for at, b in t.log if at > t0 + lost[1] and len(b) > 60) - t0 - lost[1] for k, t in terms.items()}
    return {"cols": cols, "rows": rows, "lost": lost, "keys": keys, "pings": pings, "back": back, "output": out}


setup()
what, args = sys.argv[1], [int(a) for a in sys.argv[2:]]
print(json.dumps({"start": start, "type": typing, "redraw": redraw, "outage": outage, "stop": stop, "bulk": bulk, "lan": lan, "files": files, "record": record}[what](*args)))
