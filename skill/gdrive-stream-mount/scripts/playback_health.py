#!/usr/bin/env python3
"""End-to-end playback health in IINA: buffering, dropped frames, A/V sync.

Usage: python3 playback_health.py "/Users/<you>/StreamMount/<movie>.mkv"

Plays 30 s, seeks to 50 %, plays 24 s, printing every 3 s:
  paused_for_cache  -> True means the player is waiting for data (StreamMount's job)
  buffered          -> seconds of video the player has read ahead
  dropped_vo/dec, delayed -> decoder/display can't keep up (Mac/player, not StreamMount)
  avsync            -> player's own A/V offset. It does NOT include AirPlay/Bluetooth
                       output latency, so "0.0" here can still sound late to the user.
Also prints codec, resolution and hwdec mode. Kills IINA before and after.
"""
import json, os, socket, subprocess, sys, time

F = sys.argv[1]
SOCK = "/tmp/sm_mpv.sock"
try:
    os.unlink(SOCK)
except FileNotFoundError:
    pass
subprocess.run(["killall", "IINA"], capture_output=True)
time.sleep(2)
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


t0 = time.time()
for _ in range(60):
    if g("duration"):
        break
    time.sleep(1)
time.sleep(2)
cmd("set_property", "pause", False)
print("video:", g("video-codec"), g("width"), "x", g("height"), "hwdec:", g("hwdec-current"),
      "| audio:", g("audio-codec-name"), "| fps:", g("container-fps"))


def stat(label):
    r = lambda v, n=1: None if v is None else round(v, n)
    print(f"[{time.time()-t0:5.1f}s] {label:6} pos={r(g('time-pos'), 0)} paused_for_cache={g('paused-for-cache')} "
          f"buffered={r(g('demuxer-cache-duration'))}s avsync={r(g('avsync'), 3)} "
          f"dropped_vo={g('frame-drop-count')} dropped_dec={g('decoder-frame-drop-count')} "
          f"delayed={g('vo-delayed-frame-count')} speed={r((g('cache-speed') or 0) / 1e6)}MB/s", flush=True)


for _ in range(10):
    stat("play"); time.sleep(3)
d = g("duration")
cmd("seek", d * 0.5, "absolute")
cmd("set_property", "pause", False)
print("SEEK 50%")
for _ in range(8):
    stat("seek"); time.sleep(3)
subprocess.run(["killall", "IINA"], capture_output=True)
