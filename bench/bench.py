#!/usr/bin/env python3
"""Compare download strategies against bench/testserver.

usage: python3 bench.py <glutton-binary> <url> <expected-sha256> [runs]
"""
import hashlib, json, os, shutil, subprocess, sys, tempfile, time

glutton, url, want = sys.argv[1], sys.argv[2], sys.argv[3]
runs = int(sys.argv[4]) if len(sys.argv) > 4 else 1


def sha(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def run(name, cmd, out, env=None):
    times = []
    for _ in range(runs):
        if os.path.exists(out):
            os.remove(out)
        t = time.time()
        subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=env, timeout=600)
        times.append(time.time() - t)
        assert sha(out) == want, f"{name}: checksum mismatch"
    best = sum(times) / len(times)
    size = os.path.getsize(out)
    return name, best, size / best / (1 << 20)


tmp = tempfile.mkdtemp()
fresh = os.path.join(tmp, "home-fresh")
learned = os.path.join(tmp, "home-learned")
out = os.path.join(tmp, "f.bin")


def venv(home):
    e = dict(os.environ)
    e["GLUTTON_HOME"] = home
    return e


rows = []
rows.append(run("curl (1 connection)", ["curl", "-s", "-o", out, url], out))
rows.append(run("wget (1 connection)", ["wget", "-q", "-O", out, url], out))
for n in (8, 16):
    rows.append(run(f"static {n}-way split", [glutton, url, "-o", "f.bin", "-d", tmp, "-q", "--static", "-c", str(n)], out, venv(fresh)))
# fresh: no learned profile each run
def fresh_run():
    shutil.rmtree(fresh, ignore_errors=True)
    return run("Glutton adaptive (first visit)", [glutton, url, "-o", "f.bin", "-d", tmp, "-q"], out, venv(fresh))
rows.append(fresh_run())
# learned: warm the host profile once, then measure
subprocess.run([glutton, url, "-o", "f.bin", "-d", tmp, "-q"], env=venv(learned), check=True)
rows.append(run("Glutton adaptive (learned host)", [glutton, url, "-o", "f.bin", "-d", tmp, "-q"], out, venv(learned)))

base = rows[0][1]
print(f"{'method':32} {'time':>8} {'speed':>11} {'vs curl':>8}")
for name, t, mbs in rows:
    print(f"{name:32} {t:7.1f}s {mbs:7.1f} MB/s {base / t:7.1f}x")
print(json.dumps([{"method": n, "seconds": round(t, 2), "MBps": round(s, 1)} for n, t, s in rows]))
shutil.rmtree(tmp)
