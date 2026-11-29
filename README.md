<p align="center">
  <img src="docs/images/icon.svg" width="112" alt="StreamMount icon">
</p>

<h1 align="center">StreamMount</h1>

<p align="center">
  <b>Watch videos from Google Drive on your Mac, straight from Finder, without downloading them first.</b><br>
  Shared drives, My Drive, folders shared with you: pick what you want, and it shows up as a folder.<br>
  Open a 90 GB 4K movie in IINA and jump anywhere. Only what you watch is downloaded.
</p>

---

StreamMount is **version 2** of [GDriveMount](https://github.com/shashankkongara/gdrive-mount-mac).
It packs everything that used to be scripts into **one Mac app**:

- **No Terminal and no client ID to type.** Install, sign in with Google, pick your drives.
- **Several drives or folders at once**, each a folder under `~/StreamMount`.
- **Read-only:** nothing on your Drive can be changed or deleted.
- **The same streaming engine** that plays 90 GB remuxes smoothly in GDriveMount.
- **A menu bar icon** with status, speed and what's playing.
- **Replaces GDriveMount.** It can also run next to it without touching it.

<p align="center"><img src="docs/images/finder.svg" alt="StreamMount in Finder and the menu bar panel" width="900"></p>

## Contents

1. [Install](#1-install)
2. [First launch](#2-first-launch)
3. [Everyday use](#3-everyday-use)
4. [How the app works](#4-how-the-app-works)
5. [How streaming works](#5-how-streaming-works)
6. [Building from source](#6-building-from-source)
7. [Troubleshooting](#7-troubleshooting)
8. [Project layout](#8-project-layout)

---

## 1. Install

You need **macOS 15 or newer**.

1. Get **`StreamMount.dmg`** (see [Building from source](#6-building-from-source), or a
   Release on this repo if there is one) and double-click it.
2. **Drag StreamMount into Applications.** It must run from Applications, because the
   background engine is started from there.
3. **The first time only:** in Applications, **right-click StreamMount → Open → Open**.
   - macOS asks this because the app isn't signed with a paid Apple developer account.
   - After the first time it opens normally.
   - If macOS refuses outright, go to **System Settings → Privacy & Security**, scroll down
     and click **Open Anyway**.
4. **Optional:** keep it in the Dock. While it's open, right-click its Dock icon →
   **Options → Keep in Dock**, or drag it from Applications to the Dock.

## 2. First launch

<p align="center"><img src="docs/images/setup.svg" alt="The three setup steps" width="900"></p>

The setup window walks you through three steps. Any step that's already done is skipped.

```mermaid
flowchart LR
    A([Open StreamMount]) --> B{FUSE-T<br/>installed?}
    B -- no --> C[Step 1<br/>Download and install FUSE-T<br/><i>Mac password, once</i>]
    C --> B
    B -- yes --> D{Signed in<br/>to Google?}
    D -- no --> E[Step 2<br/>Sign in with Google<br/><i>browser opens</i>]
    E --> D
    D -- yes --> F{Anything<br/>chosen?}
    F -- no --> G[Step 3<br/>Choose drives / folders<br/>or paste a link]
    G --> H([Mounted in Finder<br/>~/StreamMount])
    F -- yes --> H
```

**Step 1: FUSE-T.** This is the free driver that lets an app appear as a folder in Finder.
StreamMount downloads the official signed installer and opens it. Click through it and enter
your Mac password. The page moves on by itself when it's done.

**Step 2: Sign in with Google.** Your browser opens Google's sign-in page.
- Choose your account and allow **read-only** access.
- Google may show **"Google hasn't verified this app"**. That's expected for this app: click
  **Advanced → Go to GDriveMount**. (The sign-in screen says GDriveMount because StreamMount
  uses the same Google project.)
- When the tab says *"You're signed in"*, close it and go back to StreamMount.

**Step 3: Choose what to show in Finder.**
- **Choose from Google Drive…** opens a browser with three sections: **My Drive**,
  **Shared drives** and **Shared with me**.
  - Click **Add** next to anything to mount it.
  - Click a name to open it and add a folder inside it.
- **Or paste a Google Drive folder link** (`https://drive.google.com/drive/folders/…`) into the
  box and click **Add**. StreamMount looks up its real name.

**Where it shows up in Finder:**
- **One item added:** your home folder shows it under the item's own name (for example a shared
  drive called *Movies* appears as **Movies**), with its files directly inside.
- **Several items:** they're grouped in one **StreamMount** folder, one subfolder per item.
- **Keep it in the sidebar:** click **Open in Finder** in the app, then drag the folder from your
  home folder into Finder's sidebar (Favorites). macOS doesn't let apps add sidebar items
  themselves, so this one-time drag is up to you.
- StreamMount doesn't add a "fuse-t"/"localhost" server entry under Locations.

## 3. Everyday use

- **Watch:** open `~/StreamMount`, right-click a video and choose **Open With → IINA** (or Movist,
  VLC or QuickTime). It starts in a few seconds. Jump anywhere and it resumes within a few seconds.
- **It's automatic:** the drive mounts again at every login, even if the StreamMount app isn't
  open. Turn on **Open StreamMount at login** in Settings if you want the menu bar icon too.
- **Dock icon:** click it to bring the Drives & settings window to the front, even if it's
  hidden behind other windows. Closing the window keeps StreamMount in the menu bar;
  **Quit** closes the app, but the drive stays mounted.

### Menu bar icon

| Icon | Meaning |
|---|---|
| drive | Mounted, idle |
| drive + cloud | Downloading (you're watching something) |
| drive + ✕ | Not mounted, or setup not finished |
| drive + **!** | Google sign-in expired. Click it, then **Sign in again…** |

The panel shows:
- your account, and each mounted item (click one to open it in Finder),
- download speed, cache size, and the file that's playing,
- **Open StreamMount folder**, **Drives & settings…**, **Mount/Unmount**,
  **Restart (clears cache)**, **Show log**, **Quit**.

### Drives & settings window

| Setting | What it does |
|---|---|
| **In Finder** | Your mounted items. **−** removes one; the folder icon opens it. Add more with **Choose from Google Drive…** or a pasted link. Changes apply right away. |
| **Cache size** | *Automatic* (25% of free space, 20–150 GB) or a fixed size. Only watched parts are stored, and **the cache is wiped at every restart**. |
| **Open StreamMount at login** | Shows the menu bar icon after login. (The drive mounts either way.) |
| **Optimize IINA for streaming** | Turns off three IINA features that read dozens of files at once on a network drive ([why](#why-optimize-iina)). |
| **Advanced** | Use **your own Google client ID** instead of the built-in one, restart the engine, open the log. |
| **Sign out** | Unmounts everything and forgets your Google login. |

---

## 4. How the app works

<p align="center"><img src="docs/images/architecture.svg" alt="Architecture: player, macOS, FUSE-T, engine, cache, Google Drive, app" width="900"></p>

StreamMount is two programs in one app bundle:

| Part | Written in | Job |
|---|---|---|
| **StreamMount.app** | Swift / SwiftUI | Setup, Google sign-in, picking drives, settings, menu bar. It **controls** the engine but doesn't stream anything itself. |
| **streammount-engine** (inside the app, in `Contents/Helpers/`) | Go | The streaming file system. Runs in the background and keeps running after you quit the app. |

```mermaid
flowchart TB
    subgraph APP["StreamMount.app (what you click)"]
        UI[Setup & settings window]
        MB[Menu bar panel]
        AUTH[Google sign-in]
        PICK[Drive browser]
    end
    subgraph DISK["Files it writes (in your home folder)"]
        CFG["config.json<br/>chosen drives, cache size"]
        TOK["token.json<br/>your Google login (mode 600)"]
        PL["LaunchAgents/com.streammount.engine.plist"]
    end
    subgraph BG["Background (no window)"]
        LD[launchd] --> ENG[streammount-engine]
        ENG --> MNT[(~/StreamMount)]
    end
    AUTH --> TOK
    PICK --> CFG
    UI --> PL
    PL --> LD
    CFG --> ENG
    TOK --> ENG
    MB -. "status every 2 s<br/>127.0.0.1:5574" .-> ENG
```

### Signing in with Google, without a client ID

Every app that reads Google Drive needs an OAuth **client ID**, its identity with Google.
StreamMount ships with one built in: the GDriveMount project, which is published.
That's how Cyberduck, rclone and similar tools work too. Google treats a desktop app's client
secret as not truly secret, so embedding it is the standard approach. It's kept out of this
repository (see [Building from source](#6-building-from-source)).

The sign-in uses Google's recommended flow for desktop apps: **your normal browser + a one-time
local web page + PKCE**. StreamMount never sees your Google password.

```mermaid
sequenceDiagram
    autonumber
    actor You
    participant App as StreamMount
    participant Browser
    participant Google
    App->>App: start a one-time web server on 127.0.0.1:<random port><br/>make a secret "code verifier" (PKCE)
    App->>Browser: open Google sign-in page
    You->>Browser: choose account, Allow (read-only)
    Browser->>Google: consent
    Google-->>Browser: redirect to 127.0.0.1:<port>?code=…
    Browser->>App: delivers the one-time code
    App->>Google: exchange code + verifier
    Google-->>App: refresh token (long-lived) + access token (1 hour)
    App->>App: save refresh token to token.json (only you can read it)
    App->>App: write config.json, start the engine
```

The engine uses the refresh token to get fresh 1-hour access tokens by itself. If Google ever
revokes the login, the engine's log says so, and the menu bar icon shows **!** with a
**Sign in again** button.

### Starting and stopping the engine

The app runs the engine as a **launchd agent**, the standard macOS mechanism for background
helpers:

- **When you change something** (add or remove a drive, change cache size, sign in), the app
  rewrites `config.json` and the agent file, then restarts the engine so it mounts the new set.
- **At login**, launchd starts the engine by itself. If it ever crashes, launchd restarts it.
- **When you quit the app**, the engine keeps running and the drive stays mounted.
- **Sign out** removes the agent and unmounts.

### Coexisting with GDriveMount (v1)

Every name is different, so the two never touch each other:

| | GDriveMount (v1) | StreamMount (v2) |
|---|---|---|
| Folder | `~/GDrive` | `~/StreamMount/…` |
| Background agent | `com.gdrivemount.agent` | `com.streammount.engine` |
| Status port | 5573 | 5574 |
| Settings and login | `~/Library/Application Support/GDriveMount/rclone.conf` | `~/Library/Application Support/StreamMount/{config,token}.json` |
| Cache and log | `…/Caches/GDriveMount`, `GDriveMount.log` | `…/Caches/StreamMount`, `StreamMount.log` |
| Setup | `install.sh` in Terminal | the app |

---

## 5. How streaming works

### The path of one read

When a player shows a frame, it asks macOS for a few bytes of the file. Here's what happens to
that request:

```mermaid
flowchart TD
    P["Player: give me 32 KB at 41.2 GB"] --> F[macOS → FUSE-T → engine]
    F --> C{That 4 MB block<br/>already on disk?}
    C -- yes --> R[Read from cache<br/>reply instantly]
    C -- no --> U[Download that block<br/>URGENT: jumps the queue]
    U --> W[Save to cache] --> R
    F --> S{Part of a steady<br/>forward stream?}
    S -- "no: a one-off peek" --> X[Nothing extra<br/>no read-ahead]
    S -- "yes: you're watching" --> A[Read-ahead:<br/>queue blocks in front of you,<br/>window grows to 1 GB]
    A --> Q[8 parallel downloads<br/>nearest block first]
```

### What gets downloaded

<p align="center"><img src="docs/images/streaming.svg" alt="Blocks of a 90 GB file: cached, downloading, read-ahead, peeks" width="900"></p>

1. **Files are cut into 4 MB blocks.** The cache is a *sparse* file per video: a 90 GB movie
   whose first 2 GB you've watched takes about 2 GB of disk.
2. **"Watching" vs "peeking."** Players don't only read where you're watching. When IINA opens
   an MKV it reads the header, the index at the very end, and dozens of spots for seek-bar
   thumbnails. The engine groups reads into **streams**: runs that keep moving forward.
   - A **peek** (an isolated read) gets **only the 4 MB block it touched**.
   - A **stream** gets **read-ahead**: the blocks in front of you are downloaded before the
     player asks. The window grows as the stream keeps going, up to **1 GB ahead**.
3. **Priorities.** Blocks the player is *waiting for right now* are **urgent** and go first.
   Read-ahead comes next, nearest block first. A queued read-ahead block is promoted to urgent
   the moment it's needed.
4. **8 parallel connections.** Google's speed per connection varies a lot: most give
   12–33 MB/s, some only about 1 MB/s. Several connections at once (HTTP/1.1, one per download)
   average that out. HTTP/2 would squeeze them all into one connection.
5. **Slow connections get replaced.** If a download runs at under a quarter of the usual speed
   after 2 seconds, it's dropped and retried on a fresh connection, which usually reaches a
   faster Google server.

### When you jump to a new spot

```mermaid
sequenceDiagram
    actor You
    participant Player
    participant Engine
    participant Google
    You->>Player: drag to 1:20:00
    Player->>Engine: read at 61 GB (not cached)
    Engine->>Google: URGENT block @ 61 GB
    Google-->>Engine: 4 MB
    Engine-->>Player: data → playing again (~2–4 s)
    loop as playback continues
        Player->>Engine: next reads, moving forward
        Engine->>Engine: "this is the stream you're watching"
        Engine->>Google: read-ahead 61 → 62 GB, 8 at a time
    end
    Note over Engine: read-ahead still queued for the OLD position<br/>is cancelled, so no bandwidth is wasted
```

A stream nobody has read for 8 seconds (for example, when you pause) also has its queued
downloads cancelled.

### Folders and Finder

- **Folder listings** come from the Drive API and are kept for 60 seconds. After that the old
  list shows instantly while a fresh one loads, so new uploads appear within about a minute.
- **Google Docs, Sheets and Slides** are hidden, since they aren't real files.
  **Duplicate names** get " (2)". **Shortcuts to folders** work.
- **Spotlight is told not to index the drive** via a virtual `.metadata_never_index` file.
  Otherwise macOS would open hundreds of videos right after mounting.

### Why optimize IINA

| IINA setting | On a network drive it… | StreamMount sets |
|---|---|---|
| Seek-bar thumbnail preview | reads dozens of spots across the movie when it opens | off |
| Auto-add files in the same folder to the playlist | opens **every video in the folder** | off |
| Show playlist metadata | same, for titles and durations | off |

The engine copes with these peeks, but each one still uses bandwidth while you watch.
You can turn them back on in IINA's settings any time.

### The cache and your privacy

- Downloaded pieces live in `~/Library/Caches/StreamMount/blocks`, and the **engine deletes them
  every time it starts**: after every restart, and when you click *Restart* or change drives.
- If the cache goes over its size limit, the least recently watched closed videos are removed.
- StreamMount only ever requests **read-only** Drive access. Your login is in `token.json`,
  readable only by your user account.

---

## 6. Building from source

Requirements: macOS 15+, **Xcode Command Line Tools** (`xcode-select --install`; full Xcode is
*not* needed), and **FUSE-T** installed (for its headers). Go is downloaded automatically if it's
missing.

```bash
git clone https://github.com/shashankkongara/streammount-mac.git
```

```bash
cd streammount-mac
```

```bash
STREAMMOUNT_CLIENT_ID="…apps.googleusercontent.com" STREAMMOUNT_CLIENT_SECRET="…" bash build.sh
```

This produces `build/StreamMount.noindex/StreamMount.app` and `build/StreamMount.dmg`.
(The `.noindex` folder keeps Spotlight from listing a second copy of the app next to the one in Applications.)

- **The Google client** is written to `app/Sources/Secrets.swift`, which git ignores. If
  GDriveMount v1 is installed on the Mac, `build.sh` reads the client from it automatically, so
  you can leave out the two variables. You need a Google Cloud project with the Drive API
  enabled and a **Desktop app** OAuth client (see the GDriveMount README for the console steps).
- **Engine tests** run on any OS: `cd engine && go test -tags nofuse ./...`

## 7. Troubleshooting

| Problem | Fix |
|---|---|
| "StreamMount can't be opened" | Right-click → **Open → Open**, or **System Settings → Privacy & Security → Open Anyway**. |
| Orange banner "Move StreamMount to Applications" | Drag it into Applications and open it from there. |
| Icon shows **!** | Menu bar → **Sign in again…** |
| Folder empty or not mounted | Menu bar → **Restart**. Then **Show log** and look at the last lines. |
| "Google hasn't verified this app" | Expected: **Advanced → Go to GDriveMount → Allow**. |
| A video buffers | Click **Optimize IINA**; in Movist turn off seek-bar thumbnails; check nothing else is using your bandwidth. |

## 8. Project layout

| Path | What |
|---|---|
| `app/Sources/` | The SwiftUI app. `StreamMountApp.swift` (scenes), `AppState.swift` (state and actions), `GoogleAuth.swift` (sign-in), `DriveAPI.swift` (listing drives and folders), `Engine.swift` (launchd agent, status, FUSE-T), `MainWindow.swift` / `Browser.swift` / `MenuPanel.swift` (UI) |
| `app/Info.plist`, `app/tools/makeicon.swift` | App metadata; `makeicon.swift` renders `docs/images/icon.svg` (the one source of the app icon) at build time |
| `engine/` | The streaming engine (Go). `engine.go` (blocks, streams, scheduler), `drive.go` (Google API), `tree.go` (folders), `fs.go` (FUSE), `config.go`, `main.go` |
| `build.sh` | Builds the app and the DMG |
| `docs/images/` | The app icon (`icon.svg`) and the diagrams in this README |
| `skill/gdrive-stream-mount/` | A Claude Code skill: everything learned building StreamMount and its predecessor, with test scripts (IINA seek test, player simulator, window check) |

---

<sub>StreamMount is a personal project and isn't affiliated with Google. Google Drive is a trademark of Google LLC.</sub>
