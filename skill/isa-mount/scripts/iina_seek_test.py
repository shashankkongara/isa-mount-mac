#!/usr/bin/env python3
"""Drive IINA over mpv's JSON IPC and report real playback health.

Usage: python3 iina_seek_test.py "/Users/<you>/GDrive/<movie>.mkv"

Opens the file in IINA with an IPC socket, unpauses, plays ~15s, seeks to 50%,
then 80%, printing every 2s: position, paused_for_cache (= visible buffering),
demuxer buffer seconds and IINA's cache fill speed.
A healthy run: position advances ~2s per 2s, paused_for_cache stays False,
buffer climbs back above ~10s within seconds after each seek.

Quirks learned the hard way:
  * Quit IINA fully first (killall IINA). If IINA is mid-quit or showing a
    dialog, iina-cli starts an idle player with no file: duration stays None.
  * IINA may start paused; the script forces pause=false after load/seeks.
  * IINA resumes at the last watched position (watch_later), so "start" is
    not necessarily 0.
"""
import json, os, socket, subprocess, sys, time

F = os.path.expanduser(sys.argv[1])
SOCK = "/tmp/gdm_mpv.sock"
try:
    os.unlink(SOCK)
except FileNotFoundError:
    pass
subprocess.Popen(["/Applications/IINA.app/Contents/MacOS/iina-cli", F,
                  f"--mpv-input-ipc-server={SOCK}", "--mpv-volume=0"],
                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
for _ in range(60):
    if os.path.exists(SOCK):
        break
    time.sleep(0.5)
s = socket.socket(socket.AF_UNIX)
s.connect(SOCK)
s.settimeout(5)
buf, rid = b"", 0


def cmd(*a):
    global rid, buf
    rid += 1
    s.sendall((json.dumps({"command": list(a), "request_id": rid}) + "\n").encode())
    while True:
        while b"\n" not in buf:
            buf += s.recv(65536)
        line, buf = buf.split(b"\n", 1)
        m = json.loads(line)
        if m.get("request_id") == rid:
            return m.get("data")


def g(p):
    try:
        return cmd("get_property", p)
    except Exception:
        return None


def status(t0, label):
    tp, pc = g("time-pos"), g("paused-for-cache")
    cd, cs = g("demuxer-cache-duration"), g("cache-speed")
    r = lambda v, f: None if v is None else f(v)
    print(f"[{time.time()-t0:5.1f}s] {label:8} pos={r(tp, round)} paused_for_cache={pc} "
          f"buffered={r(cd, lambda v: round(v, 1))}s speed={r(cs, lambda v: round(v/1e6, 1))}MB/s",
          flush=True)


t0 = time.time()
for _ in range(60):
    if g("duration"):
        break
    time.sleep(1)
print(f"file opened after {time.time()-t0:.1f}s")
time.sleep(2)
cmd("set_property", "pause", False)
for _ in range(8):
    status(t0, "start"); time.sleep(2)
dur = g("duration")
for frac in (0.5, 0.8):
    cmd("seek", dur * frac, "absolute"); cmd("set_property", "pause", False)
    print(f"SEEK to {int(frac*100)}%")
    for _ in range(20):
        status(t0, f"after{int(frac*100)}"); time.sleep(2)
subprocess.run(["killall", "IINA"])
