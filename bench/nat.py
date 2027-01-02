"""Two machines in two homes, each behind a router, and a relay between them.

    nat.py ROUTER ROUTER    router: home, strict, noudp or none

home    keeps the port and lets answers in, as most home routers do
strict  uses another port for every peer, as some office and phone networks do
noudp   lets only TCP out
none    a machine with a public address

Both homes use the same private addresses, which is common. Runs as root in a
container of its own; see nat.sh.
"""
import json, os, re, subprocess, sys, time

def sh(cmd, ns=None, **kw):
    if ns:
        cmd = f"ip netns exec {ns} " + cmd
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True, timeout=60, **kw)
    if r.returncode:
        sys.exit(f"{cmd}\n{r.stdout}{r.stderr}")
    return r.stdout

def start(cmd, ns, home, **env):
    os.makedirs(home, exist_ok=True)
    return subprocess.Popen(f"ip netns exec {ns} {cmd}", shell=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                            env={**os.environ, "ACCESS_HOME": home, **env})

def link(a, b):
    sh(f"ip link add {a} type veth peer name {b}")

def delay(ns, dev):
    sh(f"tc qdisc add dev {dev} root netem delay 10ms limit 10000", ns)

sh("ip link add net type bridge && ip link set net up")
def attach(ns, ip):
    sh(f"ip netns add {ns}")
    link(f"{ns}-o", f"{ns}-i")
    sh(f"ip link set {ns}-o master net up && ip link set {ns}-i netns {ns}")
    sh(f"ip addr add {ip}/24 dev {ns}-i", ns)
    sh(f"ip link set {ns}-i up", ns); sh("ip link set lo up", ns)
    delay(ns, f"{ns}-i")

def home(name, ip, router):
    attach(name + "r", ip)
    if router == "none":
        return name + "r"
    r, h = name + "r", name + "h"
    sh(f"ip netns add {h}")
    link(f"lan-{name}", f"eth-{name}")
    sh(f"ip link set lan-{name} netns {r} && ip link set eth-{name} netns {h}")
    sh(f"ip addr add 192.168.1.1/24 dev lan-{name}", r); sh(f"ip link set lan-{name} up", r)
    sh(f"ip addr add 192.168.1.10/24 dev eth-{name}", h); sh(f"ip link set eth-{name} up", h); sh("ip link set lo up", h)
    sh("ip route add default via 192.168.1.1", h)
    sh("sysctl -qw net.ipv4.ip_forward=1", r)
    random = " --random-fully" if router == "strict" else ""
    sh(f"iptables -t nat -A POSTROUTING -o {r}-i -j MASQUERADE{random}", r)
    sh(f"iptables -A FORWARD -i {r}-i -m state --state ESTABLISHED,RELATED -j ACCEPT", r)
    sh(f"iptables -A FORWARD -i {r}-i -j DROP", r)
    if router == "noudp":
        sh("iptables -I FORWARD -p udp -j DROP", r)
    return h

host_router, client_router = sys.argv[1:3]
attach("relay", "203.0.113.1")
host, client = home("a", "203.0.113.2", host_router), home("b", "203.0.113.3", client_router)

relay = start("access relay serve --listen 203.0.113.1:443 --rate 100", "relay", "/r").stdout.readline().strip()
server = start("access serve --quiet", host, "/a", ACCESS_RELAY=relay)
server.stdout.readline()
pairing = start("access pair", host, "/a", ACCESS_RELAY=relay)
code = None
while not code:
    line = pairing.stdout.readline()
    if not line:
        sys.exit("access pair showed no code")
    code = re.search(r"[2-9A-Z]{4}-[2-9A-Z]{4}-[2-9A-Z]{2,4}", line)

env = {**os.environ, "ACCESS_HOME": "/b", "ACCESS_RELAY": relay}
sh(f"access pair {code[0]} --name there", client, env=env)
took = []
for _ in range(6):
    t = time.time()
    sh("access there true", client, env=env)
    took.append(time.time() - t)
    time.sleep(.1)
routes = [json.loads(sh("access info there", client, env=env))["route"] for _ in range(3)]
print(json.dumps({"host": host_router, "client": client_router, "routes": sorted(set(routes)), "command_ms": round(1000 * sorted(took[1:])[2])}))
