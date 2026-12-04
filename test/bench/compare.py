#!/usr/bin/env python3
"""Glutton against Gopeed (and curl), on the same simulated servers.

Every tool downloads the same file from the same local test server, the runs
alternate between tools so neither gets the warmer machine, every result is
checked against the file's SHA-256, and the median of the runs is reported.
Gopeed is run at its default (16 connections) and at 128, Glutton's ceiling,
so neither is held back by a setting.

  python3 test/bench/compare.py --glutton ./glutton --gopeed ./gopeed \\
      --testserver ./testserver --file /tmp/bench.bin --runs 3
"""
import argparse
import hashlib
import json
import os
import shutil
import socket
import statistics
import subprocess
import sys
import tempfile
import time

SCENARIOS = [
    ("Slow routes", "15% of connections land on a 300 KB/s route; the README's scenario",
     ["-per", "4M", "-total", "64M", "-slow", "0.15", "-slowrate", "300K", "-latency", "40ms"]),
    ("Clean server", "4 MB/s per connection, 64 MB/s in total, no slow routes",
     ["-per", "4M", "-total", "64M", "-slow", "0", "-latency", "40ms"]),
    ("Flaky connections", "connections are cut at random (2% chance per MB)",
     ["-per", "4M", "-total", "64M", "-slow", "0", "-latency", "40ms", "-drop", "0.02"]),
    ("Strict server", "429 for more than 8 connections at once",
     ["-per", "4M", "-total", "64M", "-slow", "0", "-latency", "40ms", "-maxconn", "8"]),
]


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def wait_port(port, timeout=10):
    end = time.time() + timeout
    while time.time() < end:
        try:
            socket.create_connection(("127.0.0.1", port), 0.2).close()
            return
        except OSError:
            time.sleep(0.05)
    sys.exit(f"test server didn't start on port {port}")


def timed(cmd, cwd, env, out_dir, want, timeout):
    t0 = time.time()
    try:
        subprocess.run(cmd, cwd=cwd, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=timeout)
    except subprocess.TimeoutExpired:
        return None, "timed out"
    took = time.time() - t0
    files = [f for f in os.listdir(out_dir) if os.path.isfile(os.path.join(out_dir, f))]
    for f in files:
        if sha256(os.path.join(out_dir, f)) == want:
            return took, ""
    return None, "wrong or missing file" if files else "no file"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--glutton", required=True)
    ap.add_argument("--gopeed", required=True)
    ap.add_argument("--testserver", required=True)
    ap.add_argument("--file", required=True)
    ap.add_argument("--runs", type=int, default=3)
    ap.add_argument("--timeout", type=int, default=600)
    ap.add_argument("--summary", help="append a Markdown table here (GitHub's job summary)")
    ap.add_argument("--json")
    ap.add_argument("--gopeed-version", default="")
    a = ap.parse_args()

    want = sha256(a.file)
    size_mb = os.path.getsize(a.file) / (1 << 20)
    name = os.path.basename(a.file)
    tools = [
        ("Glutton (Gorge, first visit)", lambda url, d: [a.glutton, url, "-o", name, "-d", d, "-q"]),
        ("Gopeed, 16 connections (its default)", lambda url, d: [a.gopeed, "-C", "16", "-D", d, url]),
        ("Gopeed, 128 connections", lambda url, d: [a.gopeed, "-C", "128", "-D", d, url]),
        ("curl, 1 connection", lambda url, d: ["curl", "-sf", "-o", os.path.join(d, name), url]),
    ]
    results = []
    for title, what, flags in SCENARIOS:
        port = free_port()
        srv = subprocess.Popen([a.testserver, "-addr", f"127.0.0.1:{port}", "-file", a.file] + flags,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        wait_port(port)
        url = f"http://127.0.0.1:{port}/{name}"
        times = {t: [] for t, _ in tools}
        notes = {t: "" for t, _ in tools}
        try:
            for r in range(a.runs):
                order = tools if r % 2 == 0 else list(reversed(tools))  # alternate who goes first
                for tname, cmd in order:
                    work = tempfile.mkdtemp()
                    out = os.path.join(work, "out")
                    os.mkdir(out)
                    env = dict(os.environ, GLUTTON_HOME=os.path.join(work, "home"), HOME=work)
                    took, err = timed(cmd(url, out), work, env, out, want, a.timeout)
                    shutil.rmtree(work, ignore_errors=True)
                    if took is None:
                        notes[tname] = err
                    else:
                        times[tname].append(took)
                    print(f"{title:18} run {r + 1}: {tname:38} {took and f'{took:6.1f}s' or err}", flush=True)
        finally:
            srv.kill()
            srv.wait()
        rows = []
        for tname, _ in tools:
            ts = times[tname]
            med = statistics.median(ts) if ts else None
            rows.append({"tool": tname, "median_s": med and round(med, 1), "runs": [round(t, 1) for t in ts],
                         "failed": a.runs - len(ts), "note": notes[tname]})
        results.append({"scenario": title, "what": what, "rows": rows})

    lines = [f"## Glutton vs Gopeed{' ' + a.gopeed_version if a.gopeed_version else ''}", "",
             f"{size_mb:.0f} MB from a local test server, median of {a.runs} runs, every file checked against its SHA-256.", ""]
    for res in results:
        lines += [f"### {res['scenario']}", "", res["what"], "", "| Tool | Median | Speed | Runs | Failed |", "|---|---:|---:|---|---:|"]
        for row in res["rows"]:
            med = row["median_s"]
            speed = f"{size_mb / med:.1f} MB/s" if med else "—"
            lines.append(f"| {row['tool']} | {f'{med:.1f} s' if med else '—'} | {speed} | {', '.join(str(t) for t in row['runs'])} | "
                         f"{row['failed']}{' (' + row['note'] + ')' if row['failed'] and row['note'] else ''} |")
        lines.append("")
    text = "\n".join(lines)
    print(text)
    if a.summary:
        with open(a.summary, "a") as f:
            f.write(text + "\n")
    if a.json:
        with open(a.json, "w") as f:
            json.dump({"gopeed": a.gopeed_version, "size_mb": round(size_mb), "runs": a.runs, "results": results}, f, indent=2)


if __name__ == "__main__":
    main()
