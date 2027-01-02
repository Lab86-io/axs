"""Exercise a four-slot host with twenty independent local access clients."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
import os
from pathlib import Path
import statistics
import subprocess
import tempfile
import threading
from time import perf_counter_ns

CLIENTS, SLOTS = 20, 4


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def run(root, binary, stack):
    def env(name):
        home = root / str(name)
        home.mkdir(exist_ok=True)
        return dict(os.environ, HOME=str(home), ACCESS_HOME=str(home / ".access"),
                    ACCESS_GRANT="", ACCESS_RELAY="off", ACCESS_AGENT="")

    def cli(name, *args, codes=(0,)):
        r = subprocess.run([binary, *args], env=env(name), stdin=subprocess.DEVNULL,
                           capture_output=True, text=True, timeout=10)
        check(r.returncode in codes, f"{args[0]} returned {r.returncode}: {r.stderr}")
        return (r.stderr if r.returncode == 255 else r.stdout).strip()

    def serve(name):
        server = stack.enter_context(subprocess.Popen(
            [binary, "serve", "--listen", "127.0.0.1:0", "--quiet", "--max-jobs", str(SLOTS)],
            env=env(name), stdout=subprocess.PIPE, text=True))
        stack.callback(server.terminate)
        return server, server.stdout.readline().strip()

    server, address = serve("worker")
    _, spare = serve("spare")
    for i in range(CLIENTS):
        key = cli(i, "id")
        cli("worker", "authorize", key, "--name", f"worker-{i}", "--ttl", "5m")
        cli(i, "host", "add", "worker", address)
        if i == 0:
            cli("spare", "authorize", key, "--name", "observer", "--ttl", "5m")
            cli(i, "host", "add", "spare", spare)

    gate = threading.Barrier(CLIENTS, timeout=10)

    def launch(i):
        return json.loads(cli(i, "exec", "worker", "-n", "--id", f"capacity-test-{i:04d}",
                              "--wait", "1ms", "--", "sleep", "60", codes=(75, 255)))

    def compete(i):
        gate.wait()
        start = perf_counter_ns()
        answer = launch(i)
        return i, answer, (perf_counter_ns() - start) / 1e6

    def stop(job):
        cli(0, "kill", "worker", job, "--signal", "KILL")
        stopped = json.loads(cli(0, "wait", "worker", job, "--wait", "5s", codes=(137,)))
        check(stopped["state"] == "signaled", "stop did not reach the job")

    try:
        with ThreadPoolExecutor(CLIENTS) as pool:
            answers = list(pool.map(compete, range(CLIENTS)))
        running, refused, times = {}, [], []
        for i, answer, delay in answers:
            times.append(delay)
            if "error" in answer:
                e = answer["error"]
                check((e["code"], e["executed"], e["retry"]) == ("too_many_jobs", "no", "same_id"), e)
                refused.append(i)
            else:
                check(answer["state"] == "running", answer)
                running[i] = answer["job"]
        check(len(running) == len(set(running.values())) == SLOTS, "unexpected number of starts")
        report = json.loads(cli(0, "capacity", "worker,spare"))
        first, second = report["hosts"]
        check(first["status"] == "full" and first["running_jobs"] == SLOTS, report)
        check(second["running_jobs"] == 0, "checking capacity launched work")
        check(report.get("recommended") == ("spare" if second["status"] == "ready" else None), report)
        owner, job = next(iter(running.items()))
        again = launch(owner)
        check(again["job"] == job and again["replayed"], "replay failed at the limit")
        stop(job)
        recovered = launch(refused[0])
        check(recovered.get("state") == "running", "retry failed after a slot opened")
        check(len(cli(0, "jobs", "worker").splitlines()) == SLOTS + 1, "unexpected job history")
        result = dict(clients=CLIENTS, started=len(running), refused=len(refused), capacity=report,
                      replayed=True, retry_after_stop=True, median_ms=statistics.median(times),
                      p95_ms=sorted(times)[18])
        status = Path("/proc") / str(server.pid) / "status"
        if status.exists():
            for line in status.read_text().splitlines():
                if line.startswith("VmHWM:"):
                    result["peak_server_kib"] = int(line.split()[1])
        print(json.dumps(result))
    finally:
        for line in cli(0, "jobs", "worker").splitlines():
            job = json.loads(line)
            if job["state"] == "running":
                stop(job["job"])


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as folder, ExitStack() as stack:
        root = Path(folder).resolve()
        binary = root / "access"
        subprocess.run(["go", "build", "-o", binary, "./cmd/access"], check=True)
        run(root, binary, stack)
