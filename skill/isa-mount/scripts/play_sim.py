#!/usr/bin/env python3
"""Player simulator: reads a file at a fixed bitrate and reports stalls.

Usage: python3 play_sim.py "/Users/<you>/GDrive/<movie>.mkv" [MB_per_sec]

Plays 90s from 30%, then seeks to 70% and plays 90s. A read that blocks
>0.5s is a stall. There is NO player-side buffer here, so this is harsher
than a real player (IINA keeps ~15-20s buffered): a few 0.5-1.5s stalls at
15 MB/s are acceptable; dozens or multi-second stalls are not.
"""
import os, sys, time

f = open(sys.argv[1], "rb", buffering=0)
S = os.fstat(f.fileno()).st_size
RATE = float(sys.argv[2] if len(sys.argv) > 2 else 15) * (1 << 20)
CH = 1 << 20


def play(start_frac, secs, label):
    f.seek(int(S * start_frac))
    t0, stalls, first, n = time.time(), [], None, 0
    while time.time() - t0 < secs:
        due = t0 + n * CH / RATE
        if time.time() < due:
            time.sleep(due - time.time())
        t = time.time(); f.read(CH); d = time.time() - t
        if first is None:
            first = d
        elif d > 0.5:
            stalls.append(round(d, 1))
        n += 1
    print(f"  {label}: start delay {first:.1f}s, played {n} MB in {time.time()-t0:.0f}s, "
          f"stalls>0.5s: {len(stalls)} {stalls[:8]}", flush=True)


play(0.30, 90, "play from 30%")
play(0.70, 90, "seek to 70%, play")
