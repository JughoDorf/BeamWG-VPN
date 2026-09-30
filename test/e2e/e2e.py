#!/usr/bin/env python3
"""End-to-end test of BeamWG in Linux network namespaces.

Topology (all routers do NAT with Linux conntrack):

    [srv] STUN + signaling 203.0.113.10
      |
    ==== "internet" bridge 203.0.113.0/24 ====
      |            |            |            |            |
    [r0] .20     [ra] .11     [rb] .12     [rc] .14     [rp] .13
    DNAT 41000   cone NAT     cone NAT     symmetric    cone NAT
      |            |            |            |            |
    [hub]        [pca]        [pcb]        [pcc]        [phone]
    creator      desktop      desktop      desktop      stock amneziawg-go

The phone runs the reference amneziawg-go with the reference awg tool,
configured from the text BeamWG puts into the QR code.

Run as root:  sudo python3 test/e2e/e2e.py --awg-go PATH --awg PATH
"""
import argparse
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time

P = "bwt-"
NETS = []
PROCS = []
ARGS = None
WORK = None
FAILURES = []


def run(*cmd, check=True, timeout=60, env=None, quiet=False):
    r = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout, env=env)
    if check and r.returncode != 0:
        raise RuntimeError(f"command failed ({r.returncode}): {' '.join(cmd)}\n{r.stdout}\n{r.stderr}")
    return r


def ns(name, *cmd, **kw):
    return run("ip", "netns", "exec", P + name, *cmd, **kw)


def add_ns(name):
    run("ip", "netns", "add", P + name)
    NETS.append(P + name)
    ns(name, "ip", "link", "set", "lo", "up")
    ns(name, "sysctl", "-qw", "net.ipv6.conf.all.disable_ipv6=1", check=False)


def link_inet(name, ip):
    a, b = f"w{name}", f"b{name}"
    run("ip", "link", "add", a, "type", "veth", "peer", "name", b)
    run("ip", "link", "set", a, "netns", P + name)
    run("ip", "link", "set", b, "netns", P + "inet")
    ns("inet", "ip", "link", "set", b, "master", "inetbr", "up")
    ns(name, "ip", "addr", "add", f"{ip}/24", "dev", a)
    ns(name, "ip", "link", "set", a, "up")


def router(name, wan_ip, lan, host, symmetric=False, dnat_port=None):
    """A NAT router with one host behind it."""
    add_ns(name)
    link_inet(name, wan_ip)
    ns(name, "sysctl", "-qw", "net.ipv4.ip_forward=1")
    add_ns(host)
    a, b = f"l{name}", f"h{host}"
    run("ip", "link", "add", a, "type", "veth", "peer", "name", b)
    run("ip", "link", "set", a, "netns", P + name)
    run("ip", "link", "set", b, "netns", P + host)
    ns(name, "ip", "addr", "add", f"{lan}.1/24", "dev", a)
    ns(name, "ip", "link", "set", a, "up")
    ns(host, "ip", "addr", "add", f"{lan}.2/24", "dev", b)
    ns(host, "ip", "link", "set", b, "up")
    ns(host, "ip", "route", "add", "default", "via", f"{lan}.1")
    # Like real home routers: unsolicited packets to the router itself are
    # dropped (otherwise Linux conntrack records them and later breaks
    # port-preserving NAT for hole punching).
    ns(name, "iptables", "-A", "INPUT", "-i", f"w{name}", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT")
    ns(name, "iptables", "-A", "INPUT", "-i", f"w{name}", "-j", "DROP")
    masq = ["iptables", "-t", "nat", "-A", "POSTROUTING", "-o", f"w{name}", "-j", "MASQUERADE"]
    if symmetric:
        masq.append("--random-fully")
    ns(name, *masq)
    if dnat_port:
        ns(name, "iptables", "-t", "nat", "-A", "PREROUTING", "-i", f"w{name}", "-p", "udp",
           "--dport", str(dnat_port), "-j", "DNAT", "--to-destination", f"{lan}.2:{dnat_port}")


def build_topology():
    add_ns("inet")
    ns("inet", "ip", "link", "add", "inetbr", "type", "bridge")
    ns("inet", "ip", "link", "set", "inetbr", "up")
    add_ns("srv")
    link_inet("srv", "203.0.113.10")
    router("r0", "203.0.113.20", "192.168.0", "hub", dnat_port=41000)
    router("ra", "203.0.113.11", "192.168.10", "pca")
    router("rb", "203.0.113.12", "192.168.20", "pcb")
    router("rc", "203.0.113.14", "192.168.40", "pcc", symmetric=True)
    router("rp", "203.0.113.13", "192.168.30", "phone")


def teardown():
    for p in PROCS:
        if p.poll() is None:
            p.send_signal(signal_int())
    deadline = time.time() + 15
    for p in PROCS:
        try:
            p.wait(max(0.1, deadline - time.time()))
        except subprocess.TimeoutExpired:
            p.kill()
    for n in reversed(NETS):
        subprocess.run(["ip", "netns", "del", n], capture_output=True)


def signal_int():
    import signal
    return signal.SIGINT


def spawn(name, *cmd, log=None):
    f = open(log or os.path.join(WORK, f"{name}.log"), "a")
    env = dict(os.environ, BEAMWG_DEBUG="1")
    p = subprocess.Popen(["ip", "netns", "exec", P + name, *cmd], stdout=f, stderr=subprocess.STDOUT, env=env)
    PROCS.append(p)
    return p


def sock(node):
    return os.path.join(WORK, f"{node}.sock")


def bw(node, *args, check=True, timeout=60):
    env = dict(os.environ, BEAMWG_SOCKET=sock(node))
    r = run("ip", "netns", "exec", P + node, ARGS.bin, *args, check=check, timeout=timeout, env=env)
    return r.stdout.strip()


def start_daemon(node):
    state = os.path.join(WORK, node)
    spawn(node, ARGS.bin, "daemon", "--state", state, "--socket", sock(node), "--log", os.path.join(WORK, f"{node}-file.log"))
    wait(f"{node} daemon", lambda: os.path.exists(sock(node)) and bw(node, "status", check=False) is not None, 10)
    bw(node, "config", "stun=203.0.113.10:3478", "signal=ntfy+http://203.0.113.10:8080")


def stop_daemon(node):
    for p in PROCS:
        if p.poll() is None and p.args[3] == P + node and "daemon" in p.args:
            p.send_signal(signal_int())
            p.wait(20)


def state(node):
    return json.loads(bw(node, "status", "--json"))


def network(node, name):
    for n in state(node)["networks"] or []:
        if n["name"] == name:
            return n
    return None


def member(node, net, member_name):
    n = network(node, net)
    for m in (n or {}).get("members", []):
        if m["name"] == member_name:
            return m
    return None


def wait(desc, fn, timeout):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            v = fn()
            if v:
                return v
        except Exception as e:  # noqa: BLE001
            last = e
        time.sleep(0.5)
    raise AssertionError(f"timeout waiting for {desc}" + (f" (last error: {last})" if last else ""))


class StopScenario(Exception):
    pass


def check(desc, fn):
    t = time.time()
    try:
        fn()
        print(f"  OK   {desc} ({time.time() - t:.1f}s)", flush=True)
    except Exception as e:  # noqa: BLE001
        print(f"  FAIL {desc}: {e}", flush=True)
        FAILURES.append(desc)
    if ARGS.stop_after and ARGS.stop_after in desc:
        raise StopScenario()


def ensure(cond, msg):
    if not cond:
        raise AssertionError(msg)


def ping(node, ip, count=3):
    r = ns(node, "ping", "-c", str(count), "-W", "2", "-i", "0.3", ip, check=False, timeout=30)
    if r.returncode != 0:
        raise AssertionError(f"ping {ip} from {node} failed:\n{r.stdout}")
    return r.stdout


UDP_LISTEN = r"""
import socket, sys
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("0.0.0.0", int(sys.argv[1])))
s.settimeout(float(sys.argv[2]))
try:
    data, addr = s.recvfrom(2048)
    print(addr[0], data.decode())
except socket.timeout:
    print("TIMEOUT")
"""

UDP_BCAST = r"""
import socket, sys, time
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
for i in range(int(sys.argv[3])):
    s.sendto(sys.argv[2].encode(), (sys.argv[1], 4445))
    time.sleep(0.3)
"""


def listen_udp(node, port, secs):
    f = open(os.path.join(WORK, f"udp-{node}-{port}.out"), "w")
    p = subprocess.Popen(["ip", "netns", "exec", P + node, sys.executable, "-c", UDP_LISTEN, str(port), str(secs)],
                         stdout=f, stderr=subprocess.STDOUT)
    return p, f.name


def phone_up(conf_text):
    """Configures the reference AmneziaWG implementation like a phone app."""
    iface = {}
    wg_lines = []
    for line in conf_text.splitlines():
        k, _, v = line.partition("=")
        key = k.strip().lower()
        if key in ("address", "mtu", "dns"):
            iface[key] = v.strip()
            continue
        wg_lines.append(line)
    setconf = os.path.join(WORK, "phone.awg.conf")
    with open(setconf, "w") as f:
        f.write("\n".join(wg_lines) + "\n")
    env = dict(os.environ, WG_PROCESS_FOREGROUND="1")
    f = open(os.path.join(WORK, "phone-awg.log"), "w")
    p = subprocess.Popen(["ip", "netns", "exec", P + "phone", ARGS.awg_go, "-f", "awg0"], stdout=f, stderr=subprocess.STDOUT, env=env)
    PROCS.append(p)
    wait("awg0 interface", lambda: ns("phone", "ip", "link", "show", "awg0", check=False).returncode == 0, 10)
    ns("phone", ARGS.awg, "setconf", "awg0", setconf)
    ns("phone", "ip", "addr", "add", iface["address"], "dev", "awg0")
    ns("phone", "ip", "link", "set", "awg0", "mtu", iface.get("mtu", "1280"), "up")
    return iface["address"].split("/")[0]


def main():
    global ARGS, WORK
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", default=None, help="beamwg binary (built if omitted)")
    ap.add_argument("--awg-go", default=shutil.which("amneziawg-go"), help="reference amneziawg-go binary")
    ap.add_argument("--awg", default=shutil.which("awg"), help="reference awg tool")
    ap.add_argument("--keep", action="store_true", help="keep the work directory")
    ap.add_argument("--hold", type=int, default=0, help="seconds to keep the topology up after the scenario")
    ap.add_argument("--stop-after", default="", help="stop the scenario after this check (debugging)")
    ARGS = ap.parse_args()
    if os.geteuid() != 0:
        sys.exit("must run as root")
    WORK = tempfile.mkdtemp(prefix="beamwg-e2e-")
    if not ARGS.bin:
        ARGS.bin = os.path.join(WORK, "beamwg")
        root = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
        subprocess.run(["go", "build", "-o", ARGS.bin, "./cmd/beamwg"], cwd=root, check=True)
    print("work dir:", WORK)
    try:
        build_topology()
        spawn("srv", ARGS.bin, "signal-server", "--listen", "203.0.113.10:8080", "--stun", "203.0.113.10:3478")
        pcap = subprocess.Popen(["ip", "netns", "exec", P + "inet", "tcpdump", "-i", "inetbr", "-w", os.path.join(WORK, "inet.pcap"), "-U", "udp"],
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        PROCS.append(pcap)
        for n in ("hub", "pca", "pcb", "pcc"):
            start_daemon(n)
        try:
            scenario()
        except StopScenario:
            pass
        if ARGS.hold:
            print(f"holding topology for {ARGS.hold}s (work dir {WORK})", flush=True)
            time.sleep(ARGS.hold)
    finally:
        teardown()
        if FAILURES:
            print("\nFAILED:", ", ".join(FAILURES))
            for n in ("hub", "pca", "pcb", "pcc"):
                path = os.path.join(WORK, f"{n}.log")
                if os.path.exists(path):
                    print(f"\n----- {n} log (tail) -----")
                    print("".join(open(path).readlines()[-60:]))
        if not ARGS.keep and not FAILURES:
            shutil.rmtree(WORK, ignore_errors=True)
    sys.exit(1 if FAILURES else 0)


def scenario():
    NET = "Игровая сеть"
    bw("hub", "profile", "HubPC")
    bw("pca", "profile", "PC-A")
    bw("pcb", "profile", "PC-B")
    bw("pcc", "profile", "PC-C")
    print(bw("hub", "create", NET, "--subnet", "10.144.50.0/24", "--port", "41000"))

    def hub_ready():
        n = network("hub", NET)
        return n and n["state"] == "online" and n.get("public_endpoint") == "203.0.113.20:41000"
    check("hub online, public endpoint discovered via STUN", lambda: wait("hub endpoint", hub_ready, 20))
    link = bw("hub", "invite", NET)
    print("  invite:", link[:90] + "...")
    check("invite link format", lambda: ensure(link.startswith("beamwg://join?net=") and "pubkey=" in link and "203.0.113.20%3A41000" in link, link))

    for n in ("pca", "pcb", "pcc"):
        bw(n, "join", link)
    for n in ("pca", "pcb", "pcc"):
        check(f"{n} joined and online", lambda n=n: wait(f"{n} online", lambda: (network(n, NET) or {}).get("state") == "online", 30))

    addr = {n: network(n, NET)["address"] for n in ("pca", "pcb", "pcc")}
    print("  addresses:", addr)
    check("pca -> hub ping through the tunnel", lambda: ping("pca", "10.144.50.1"))
    check("hub -> pcb ping", lambda: ping("hub", addr["pcb"]))

    def direct(a, b_name):
        m = member(a, NET, b_name)
        return m and m["path"] == "direct"
    check("pca <-> pcb direct P2P path (hole punching through two NATs)",
          lambda: wait("direct path", lambda: direct("pca", "PC-B") and direct("pcb", "PC-A"), 45))
    check("pca -> pcb ping (P2P)", lambda: ping("pca", addr["pcb"]))

    def stable_p2p():
        r = ns("pca", "ping", "-c", "60", "-i", "0.25", "-W", "1", "-q", addr["pcb"], check=False, timeout=60)
        loss = r.stdout.split("% packet loss")[0].rsplit(" ", 1)[-1] if "% packet loss" in r.stdout else "100"
        ensure(float(loss) <= 3, f"packet loss {loss}%:\n{r.stdout}")
        ensure(direct("pca", "PC-B"), "path is no longer direct")
    check("P2P path stays up (60 pings over 15 s)", stable_p2p)

    def relayed():
        m = member("pca", NET, "PC-C")
        return m and m["path"] == "relay"
    check("pca <-> pcc (symmetric NAT) falls back to relay via hub", lambda: wait("relay", relayed, 30))
    check("pca -> pcc ping through the hub relay", lambda: ping("pca", addr["pcc"]))

    # --- phone ---------------------------------------------------------
    conf_path = os.path.join(WORK, "phone.conf")
    out = bw("hub", "phone", "add", NET, "Телефон", f"--conf={conf_path}", f"--png={conf_path}.png")
    conf = open(conf_path).read()
    print("  phone config:\n    " + conf.replace("\n", "\n    "))
    check("QR PNG generated", lambda: ensure(open(conf_path + ".png", "rb").read(8) == b"\x89PNG\r\n\x1a\n", "no png"))
    check("phone config has AmneziaWG parameters", lambda: ensure(all(k in conf for k in ("Jc =", "Jmin =", "Jmax =", "S1 =", "S2 =", "H1 =", "H2 =", "H3 =", "H4 =", "Endpoint = 203.0.113.20:41000")), conf))
    phone_ip = None
    if ARGS.awg_go and ARGS.awg:
        phone_ip = phone_up(conf)
        check("phone (reference amneziawg-go) -> hub ping", lambda: ping("phone", "10.144.50.1", count=4))
        check("phone -> pca ping (hub routes in-process)", lambda: ping("phone", addr["pca"]))
        check("pcb -> phone ping", lambda: ping("pcb", phone_ip))
        check("hub shows phone online", lambda: wait("phone online", lambda: (member("hub", NET, "Телефон") or {}).get("online"), 10))
    else:
        print("  SKIP phone tests (need --awg-go and --awg)")

    # --- broadcast relay ------------------------------------------------
    lb, outb = listen_udp("pcb", 4445, 8)
    lc, outc = listen_udp("pcc", 4445, 8)
    lp, outp = (listen_udp("phone", 4445, 8) if phone_ip else (None, None))
    time.sleep(0.5)
    ns("pca", sys.executable, "-c", UDP_BCAST, "10.144.50.255", "LAN-GAME-DISCOVERY", "5")
    for p in (lb, lc, lp):
        if p:
            p.wait(15)

    def got(path, expect_src):
        s = open(path).read().strip()
        if not s.startswith(expect_src + " LAN-GAME-DISCOVERY"):
            raise AssertionError(f"received {s!r}")
    check("broadcast from pca reaches pcb (P2P, encapsulated)", lambda: got(outb, addr["pca"]))
    check("broadcast from pca reaches pcc (via hub relay)", lambda: got(outc, addr["pca"]))
    if phone_ip:
        check("broadcast from pca reaches the phone as unicast", lambda: got(outp, addr["pca"]))

    # --- chat -------------------------------------------------------------
    check("presence: pcb sees PC-A in chat", lambda: wait("presence", lambda: (member("pcb", NET, "PC-A") or {}).get("chat_online"), 20))
    bw("pca", "chat", NET, "Привет всем! Сервер на 25565")
    for n in ("pcb", "hub", "pcc"):
        check(f"chat message delivered to {n}", lambda n=n: wait("chat", lambda: "Привет всем! Сервер на 25565" in bw(n, "chat", NET), 10))

    # --- obfuscation on the wire -----------------------------------------
    def no_plain_wireguard():
        time.sleep(1)
        r = run("tcpdump", "-r", os.path.join(WORK, "inet.pcap"), "-nn", "-x", "udp", check=False, timeout=60)
        # Look for classic WireGuard handshake initiations: UDP length 156
        # (148 byte payload) starting with 01 00 00 00.
        bad = 0
        lines = r.stdout.splitlines()
        for i, line in enumerate(lines):
            if "length 148" in line and i + 2 < len(lines) and "0100 0000" in lines[i + 2]:
                bad += 1
        if bad:
            raise AssertionError(f"{bad} plain WireGuard handshakes seen on the wire")
        if "length" not in r.stdout:
            raise AssertionError("no traffic captured")
    check("no plain WireGuard handshake signatures on the wire", no_plain_wireguard)

    # --- signaling-assisted join to a hub behind NAT without port forwarding
    NET2 = "Вторая"
    bw("pca", "create", NET2, "--subnet", "10.144.60.0/24")
    wait("pca hub", lambda: (network("pca", NET2) or {}).get("state") == "online" and network("pca", NET2).get("candidates"), 20)
    link2 = bw("pca", "invite", NET2)
    bw("pcb", "join", link2)
    check("pcb joins a hub behind NAT (signaling + hole punching)",
          lambda: wait("pcb in NET2", lambda: (network("pcb", NET2) or {}).get("state") == "online", 60))
    check("pcb -> pca ping in the second network", lambda: ping("pcb", "10.144.60.1"))

    # --- persistence and removal --------------------------------------
    stop_daemon("pcb")
    start_daemon("pcb")
    check("pcb reconnects after a restart", lambda: wait("pcb back", lambda: (network("pcb", NET) or {}).get("state") == "online", 40))
    check("pcb -> pca ping after restart", lambda: ping("pcb", addr["pca"]))
    key_c = member("hub", NET, "PC-C")["key"]
    bw("hub", "kick", NET, key_c, "--ban")
    check("kicked member is refused", lambda: wait("pcc removed", lambda: (network("pcc", NET) or {}).get("state") == "error", 60))
    wait("pcb back in NET2", lambda: (network("pcb", NET2) or {}).get("state") == "online", 60)
    bw("pcb", "leave", NET2)
    check("leaving removes the member at the hub", lambda: wait("left", lambda: member("pca", NET2, "PC-B") is None, 20))

    def adapters_removed():
        stop_daemon("pca")
        r = ns("pca", "ip", "-o", "link", check=False)
        ensure("bwg-" not in r.stdout, f"virtual adapters left behind:\n{r.stdout}")
    check("stopping the service removes the virtual adapters", adapters_removed)


if __name__ == "__main__":
    main()
