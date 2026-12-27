<p align="center">
  <img src="docs/images/icon.svg" width="112" alt="ISA Mount icon">
</p>

<h1 align="center">ISA Mount</h1>


<p align="center">
  <b>Watch videos from Google Drive on your Mac, straight from Finder, without downloading them first.</b><br>
  Shared drives, My Drive, folders shared with you: pick what you want, and it shows up as a folder.<br>
  Open a 90 GB 4K movie in IINA and jump anywhere. Only what you watch is downloaded.
</p>

---

ISA Mount is **one Mac app** that does it all:

- **No Terminal and no client ID to type.** Install, sign in with Google, pick your drives.
- **Several drives or folders at once**, from **several Google accounts**, each a folder under `~/ISA Mount`.
- **A built-in file browser:** sort by date, search the whole drive, see thumbnails, play,
  rename, move, make folders, trash with undo, upload, and **unzip zips that are on Drive**.
- **Copy both ways, fast:** copy, paste or drag files between your Mac and Google Drive, in Finder
  or in the app. Several go at once, and every file is checked on arrival.
- **Organise from Finder too:** rename, move, new folder and Move to Trash change Google Drive.
- **Keep on this Mac**, **Continue Watching**, **Share**, **Storage** and an **auto-upload folder**.
- **Refresh** picks up new files at once, even while a video plays.
- **A streaming engine built for video** that plays 90 GB 4K remuxes smoothly, seeking included.
- **A menu bar icon** with status, speed, what's playing and unzip progress.

<p align="center"><img src="docs/images/finder.svg" alt="ISA Mount in Finder and the menu bar panel" width="900"></p>

## Contents

1. [Install](#1-install)
2. [First launch](#2-first-launch)
3. [Everyday use](#3-everyday-use): the file browser, Finder, unzip, accounts
4. [How the app works](#4-how-the-app-works)
5. [How streaming works](#5-how-streaming-works)
6. [Building from source](#6-building-from-source)
7. [Troubleshooting](#7-troubleshooting)
8. [Project layout](#8-project-layout)

---

## 1. Install

You need **macOS 15 or newer**.

1. Get **`ISA Mount.dmg`** (see [Building from source](#6-building-from-source), or a
   Release on this repo if there is one) and double-click it.
2. **Drag ISA Mount into Applications.** It must run from Applications, because the
   background engine is started from there.
3. **The first time only:** in Applications, **right-click ISA Mount → Open → Open**.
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
    A([Open ISA Mount]) --> B{FUSE-T<br/>installed?}
    B -- no --> C[Step 1<br/>Download and install FUSE-T<br/><i>Mac password, once</i>]
    C --> B
    B -- yes --> D{Signed in<br/>to Google?}
    D -- no --> E[Step 2<br/>Sign in with Google<br/><i>browser opens</i>]
    E --> D
    D -- yes --> F{Anything<br/>chosen?}
    F -- no --> G[Step 3<br/>Choose drives / folders<br/>or paste a link]
    G --> H([Mounted in Finder<br/>~/ISA Mount])
    F -- yes --> H
```

**Step 1: FUSE-T.** This is the free driver that lets an app appear as a folder in Finder.
ISA Mount downloads the official signed installer and opens it. Click through it and enter
your Mac password. The page moves on by itself when it's done.

**Step 2: Sign in with Google.** Your browser opens Google's sign-in page.
- Choose your account and allow access. ISA Mount asks for full Drive access so you can
  organise files; untick it on Google's page if you only want to watch (the app then stays read-only).
- Google may show **"Google hasn't verified this app"**. That's expected for this app: click
  **Advanced → Go to GDriveMount**. (GDriveMount is the name of the Google project ISA Mount
  signs in through.)
- When the tab says *"You're signed in"*, close it and go back to ISA Mount.

**Step 3: Choose what to show in Finder.**
- **Choose from Google Drive…** opens a browser with three sections: **My Drive**,
  **Shared drives** and **Shared with me**.
  - Click **Add** next to anything to mount it.
  - Click a name to open it and add a folder inside it.
- **Or paste a Google Drive folder link** (`https://drive.google.com/drive/folders/…`) into the
  box and click **Add**. ISA Mount looks up its real name.

**Where it shows up in Finder:**
- **One item added:** your home folder shows it under the item's own name (for example a shared
  drive called *Movies* appears as **Movies**), with its files directly inside.
- **Several items:** they're grouped in one **ISA Mount** folder, one subfolder per item.
- **Keep it in the sidebar:** in Finder, press ⇧⌘H to open your home folder, then drag
  **ISA Mount** (or your one drive's name) into Finder's sidebar (Favorites). macOS doesn't let apps add sidebar items
  themselves, so this one-time drag is up to you.
- ISA Mount doesn't add a "fuse-t"/"localhost" server entry under Locations.

## 3. Everyday use

- **Watch:** open `~/ISA Mount`, right-click a video and choose **Open With → IINA** (or Movist,
  VLC or QuickTime). It starts in a few seconds. Jump anywhere and it resumes within a few seconds.
- **It's automatic:** the drive mounts again at every login, even if the ISA Mount app isn't
  open. Turn on **Open ISA Mount at login** in Settings if you want the menu bar icon too.
- **Dock icon:** click it to bring the ISA Mount window to the front, even if it's
  hidden behind other windows. Closing the window keeps ISA Mount in the menu bar;
  **Quit** closes the app, but the drive stays mounted.
- **New files on Drive:** click **Refresh** (menu bar, or ↻ / ⌘R in the window). Finder and the
  browser show them straight away, and a video that's playing keeps playing.

### The file browser

The ISA Mount window is a file browser for your drives, so you don't need Finder at all.

| Part | What it does |
|---|---|
| **Sidebar** | Your drives, then **Recent**, **Starred** and **Trash** for each account, **Continue Watching**, **On This Mac**, **Transfers**, **Storage**, and **Accounts & Settings**. |
| **List** | Name, Date Modified, Size, Kind. Click a column to sort; it starts newest first. **Folders on top** and **Videos and folders only** are in the filter menu. |
| **Thumbnails** | ⌘1 switches to a grid with video thumbnails and lengths. |
| **Search** | Typing filters the folder you're in. Press **Return** to search the whole drive. |
| **Details** | ⌘I shows a preview, size, dates, resolution and length, with **Play**. |
| **Play** | Double-click. Right-click → **Open With** for another player, or set **Play videos with** in Settings. |
| **Organise** | Rename (⇧⌘R, or several at once with find and replace), **New Folder** (⇧⌘N), drag onto a folder, the path bar or the sidebar to move, **Move to…** (⇧⌘M), Cut / Move Files Here (⇧⌘X / ⇧⌘V), Duplicate, Star, Copy Link, Open in Google Drive, Show in Finder. |
| **Trash** | ⌘⌫ moves to Google Drive's trash; **⌘Z** undoes the last rename, move, trash or new folder, also when you've gone to another folder or account since. **Put Back** in the Trash view restores. Nothing is ever deleted permanently. |
| **Quick Look** | Press **Space** to look at the selected files, as in Finder. |
| **Copy** | ⌘C and ⌘V, or **Copy** and **Paste** in the right-click menu: within a drive, to another account, or into Finder. You can also drag a file out of the window. See [Copying files](#copying-files). |
| **Upload** | Drag files or whole folders from Finder into the window. Five files go up at a time. After a dropped connection an upload carries on where it was; one that failed can be tried again. Uploads run in the app, so quitting asks first. |
| **Transfers** | Everything that is going up or down, with speed and time left. **Pause**, **Resume**, **Stop**, and a speed limit that leaves room for a film. |
| **Keep on This Mac** | Right-click a file or folder to download it for offline use. It's listed under **On This Mac**, where one click removes the copy again. |
| **Continue Watching** | The videos you opened last, with **Next Episode** for the one that comes after it in its folder. |
| **Share** | Right-click → **Share…** gives someone access by email, or everyone who has the link, and shows who can open the file now. |
| **Zip** | **Put in a Zip** makes a zip next to the files. It holds them together but doesn't make them smaller. |
| **Storage** | The largest folders and files of a drive, and files that are there twice. |
| **Auto-upload** | Right-click an empty spot in a folder → **Auto-Upload a Mac Folder Here…**. Files you add to that Mac folder from then on go up once each, while ISA Mount is open. |
| **Unzip** | Right-click a `.zip` → **Unzip to Folder**. See below. |

### Organising in Finder

With full access, Finder changes Google Drive directly: **rename** (click the name),
**move** (drag into a folder), **New Folder** (⇧⌘N) and **Move to Trash** (⌘⌫, goes to Drive's
trash). The items you added at the top level can't be renamed or moved, folders must be empty
before Finder deletes them.

### Copying files

Copy, paste, move or drag, in Finder or in the ISA Mount window. There is nothing to switch on.

- **To your Mac:** a long copy uses up to 16 connections, so it's usually as fast as your line.
- **To Google Drive with Finder:** Finder is done almost at once, because it hands the file to ISA
  Mount, which uploads it in the background (up to eight at a time). That needs free disk space for
  the copy, and it carries on after a restart. **Transfers** shows when a file really is on Google
  Drive, or why it isn't, for example because the drive is full.
- **Between two accounts:** copy in one, paste in the other. The bytes pass through your Mac without
  being saved on it.
- **Stop** puts files that weren't uploaded yet in the Mac's Trash: after a move they are the only copy.
- Google allows 750 GB of uploads per person per day.

### Unzipping zips on Drive

Right-click a zip in the browser → **Unzip to Folder**. A folder named like the zip appears next
to it, with the zip's folders and file dates. A banner at the top of the window (and the menu
bar menu) shows percent, speed and time left; **Stop** ends it and keeps what's done.

- Google Drive can't unzip on its servers, so every byte comes down to your Mac and goes back
  up. Nothing is written to your disk: the zip is read in place and each file is streamed
  straight into an upload. Speed is set by your upload speed (about 40 MB/s on a fast line,
  so 100 GB takes around 45 minutes). Google allows about 750 GB of uploads per day.
- It keeps going when you close the window or quit the app, but stops if the drive restarts.
  (The app doesn't restart the drive by itself while a zip is being unpacked.)
- `__MACOSX` and `.DS_Store` clutter is skipped. Password-protected files are skipped and listed.

### Several Google accounts

**Accounts & Settings → Add another Google account**. Each account's drives can be browsed and
added separately; its ⋯ menu has **Sign in again…** and **Remove account…**. When two items have
the same name, the app shows the account below it, and Finder calls the second one
*My Drive (2)*. Files can be copied from one account to another, but not moved (Google doesn't allow it).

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
- transfers in progress,
- **Open ISA Mount folder**, **Browse files…**, **Refresh**, **Mount/Unmount**,
  **Restart (clears cache)**, **Show log**, **Quit**.

### Accounts & Settings

| Setting | What it does |
|---|---|
| **Google accounts** | Add, sign in again, or remove accounts. |
| **In Finder** | Your mounted items, with a note when one can't be opened any more. **−** removes one; the folder icon opens it. Add more with **Browse…** next to an account, or a pasted link. Changes apply right away, or, while a file is open or a zip is being unpacked, as soon as that ends. |
| **Appearance** | *Like the Mac*, *Light* or *Dark*, and the [dark theme](#dark-themes). |
| **Cache size** | *Automatic* (25% of free space, 20–150 GB) or a fixed size. Only watched parts are stored, the last 5 GB of your disk are left alone, and **the cache is wiped at every restart**. |
| **Play videos with** | The player the browser opens videos in. |
| **Auto-upload** | The Mac folders that upload by themselves; **−** stops one. |
| **Open ISA Mount at login** | Shows the menu bar icon after login. (The drive mounts either way.) |
| **Optimize IINA for streaming** | Turns off three IINA features that read dozens of files at once on a network drive ([why](#why-optimize-iina)). |
| **Advanced** | Use **your own Google client ID** instead of the built-in one, restart the engine, open the log. |

### Dark themes

**Accounts & Settings → Appearance** has eight dark looks: **Midnight**, **Graphite**, **Black**,
**Ocean**, **Forest**, **Ember**, **Plum**, and **Mac**, which is macOS's own dark look. They are used
whenever the app is dark: always with *Dark*, or when your Mac is dark with *Like the Mac*.

Below them are the four colors of the chosen theme: **Background**, **Sidebar**, **Bars and boxes**
and **Accent**. Click one to change it. Each theme keeps your changes, and **Reset Colors** brings its
own back. A color that would make text hard to read is moved just far enough, so a very bright
background comes out darker than you picked it. (The Mac look has no colors to change.)

---

## 4. How the app works

<p align="center"><img src="docs/images/architecture.svg" alt="Architecture: player, macOS, FUSE-T, engine, cache, Google Drive, app" width="900"></p>

ISA Mount is two programs in one app bundle:

| Part | Written in | Job |
|---|---|---|
| **ISA Mount.app** | Swift / SwiftUI | Setup, Google sign-in, picking drives, settings, menu bar. It **controls** the engine but doesn't stream anything itself. |
| **ISA Mount Engine** (inside the app, in `Contents/Helpers/`) | Go | The streaming file system. Runs in the background and keeps running after you quit the app. |

```mermaid
flowchart TB
    subgraph APP["ISA Mount.app (what you click)"]
        UI[Setup & settings window]
        MB[Menu bar panel]
        AUTH[Google sign-in]
        PICK[Drive browser]
    end
    subgraph DISK["Files it writes (in your home folder)"]
        CFG["config.json<br/>chosen drives, cache size"]
        TOK["token.json<br/>your Google login (mode 600)"]
        PL["LaunchAgents/com.isamount.engine.plist"]
    end
    subgraph BG["Background (no window)"]
        LD[launchd] --> ENG[ISA Mount Engine]
        ENG --> MNT[(~/ISA Mount)]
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
ISA Mount ships with one built in: the author's published Google project (named "GDriveMount", which is why Google's sign-in screen shows that name).
That's how Cyberduck, rclone and similar tools work too. Google treats a desktop app's client
secret as not truly secret, so embedding it is the standard approach. It's kept out of this
repository (see [Building from source](#6-building-from-source)).

The sign-in uses Google's recommended flow for desktop apps: **your normal browser + a one-time
local web page + PKCE**. ISA Mount never sees your Google password.

```mermaid
sequenceDiagram
    autonumber
    actor You
    participant App as ISA Mount
    participant Browser
    participant Google
    App->>App: start a one-time web server on 127.0.0.1:<random port><br/>make a secret "code verifier" (PKCE)
    App->>Browser: open Google sign-in page
    You->>Browser: choose account, Allow
    Browser->>Google: consent
    Google-->>Browser: redirect to 127.0.0.1:<port>?code=…
    Browser->>App: delivers the one-time code
    App->>Google: exchange code + verifier
    Google-->>App: refresh token (long-lived) + access token (1 hour)
    App->>App: save refresh token to token-<account>.json (only you can read it)
    App->>App: write config.json, start the engine
```

The engine uses the refresh token to get fresh 1-hour access tokens by itself. If Google ever
revokes the login, the menu bar icon shows **!** with a **Sign in again** button. Your other
accounts keep working.

### Starting and stopping the engine

The app runs the engine as a **launchd agent**, the standard macOS mechanism for background
helpers:

- **When you change something** (add or remove a drive, change cache size, sign in), the app
  rewrites `config.json` and the agent file, then restarts the engine so it mounts the new set.
  If a file on the drive is open or a zip is being unpacked, it waits for that to end first and
  says so; **Restart now** doesn't wait.
- **At login**, launchd starts the engine by itself, and it waits for the network. If it ever
  crashes, launchd restarts it.
- **When you quit the app**, the engine keeps running and the drive stays mounted.
- **After an update**, the app notices that the older engine is still running and restarts it.
- **Removing the last item or account** unmounts the drive and removes the agent.

The app and the engine talk over `127.0.0.1:5574`, which only programs on your Mac can use, not
web pages:

| Address | What it does |
|---|---|
| `GET /status` | Version, state (`starting`, `waiting` for Google, `mounted`, `sign_in` needed), open files, speed, cache, accounts, the last problem |
| `GET /locate?account=…&ids=…` | Where a Drive file is under `~/ISA Mount` |
| `GET /locate/in?account=…&ids=…` | The same for everything in a folder |
| `GET /jobs` | Unzips, zips and copies between accounts |
| `POST /refresh`, `/unzip`, `/zip`, `/copy`, `/jobs/cancel`, `/uploads/…`, `/keeps/…`, `/limit` | Changes; they need the header `X-ISA-Mount: 1` |

### Where ISA Mount keeps things

| What | Where |
|---|---|
| Your drives in Finder | `~/ISA Mount` |
| Background engine | launchd agent `com.isamount.engine`, status at `127.0.0.1:5574` |
| Settings and Google login | `~/Library/Application Support/ISA Mount/config.json` and `token-*.json` (only you can read them) |
| Files waiting to go up, and files kept on this Mac | `~/Library/Application Support/ISA Mount/Uploads` and `On This Mac` |
| Cache and log | `~/Library/Caches/ISA Mount`, `~/Library/Logs/ISA Mount.log` |

Updating from a version that used older internal names moves your settings, sign-ins and
background engine over automatically on first launch.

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
    U --> W["Reply as soon as those 32 KB are there<br/>the rest of the block follows"]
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
3. **Priorities.** Blocks the player is *waiting for right now* are **urgent** and go first; a few
   connections do nothing else, so they never wait for a slot. Read-ahead comes next, nearest
   block first. A queued read-ahead block is promoted to urgent the moment it's needed.
4. **No waiting for whole blocks.** A read is answered as soon as its own bytes have arrived.
   On a slow line that is the difference between one second and several.
5. **8 parallel connections.** Google's speed per connection varies a lot: most give
   12–33 MB/s, some only about 1 MB/s. Several connections at once (HTTP/1.1, one per download)
   average that out. HTTP/2 would squeeze them all into one connection. On a slow line fewer run
   at once, so the block you need next gets most of it.
6. **Slow connections get replaced.** The engine knows how fast your connections usually are.
   One that runs at under a quarter of that is noticed after 0.6 seconds of data and carries on
   from where it was on a fresh connection, which usually reaches a faster Google server. If the
   player is already waiting for the block, a second connection races the first one instead.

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
    Google-->>Engine: the first bytes of it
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
  list shows instantly while a fresh one loads, so new uploads appear within about a minute,
  or at once with **Refresh** (the engine drops its listings and bumps folder dates, so macOS
  asks again on the next look).
- **Google Docs, Sheets and Slides** are hidden, since they aren't real files.
  **Duplicate names** get " (2)". **Shortcuts to folders** work.
- **Spotlight is told not to index the drive** via a virtual `.metadata_never_index` file.
  Otherwise macOS would open hundreds of videos right after mounting.

### Why optimize IINA

| IINA setting | On a network drive it… | ISA Mount sets |
|---|---|---|
| Seek-bar thumbnail preview | reads dozens of spots across the movie when it opens | off |
| Auto-add files in the same folder to the playlist | opens **every video in the folder** | off |
| Show playlist metadata | same, for titles and durations | off |

The engine copes with these peeks, but each one still uses bandwidth while you watch.
You can turn them back on in IINA's settings any time.

### The cache and your privacy

- Downloaded pieces live in `~/Library/Caches/ISA Mount/blocks`, and the **engine deletes them
  every time it starts**: after every restart, and when you click *Restart* or change drives.
- If the cache goes over its size limit, or the disk gets full, the parts you watched longest ago
  are removed, also from a video that is still open.
- Your logins are in `token-<account>.json`, readable only by your user account. Without full
  access the drive is read-only; with it, ISA Mount only changes files when you rename, move,
  trash, copy, upload, share, zip or unzip.

---

## 6. Building from source

Requirements: macOS 15+, **Xcode Command Line Tools** (`xcode-select --install`; full Xcode is
*not* needed), and **FUSE-T** installed (for its headers). Go is downloaded automatically if it's
missing or too old.

```bash
git clone https://github.com/shashankkongara/isa-mount-mac.git
```

```bash
cd isa-mount-mac
```

```bash
ISAMOUNT_CLIENT_ID="…apps.googleusercontent.com" ISAMOUNT_CLIENT_SECRET="…" bash build.sh
```

This produces `build/ISAMount.noindex/ISA Mount.app` and `build/ISA Mount.dmg`.
(The `.noindex` folder keeps Spotlight from listing a second copy of the app next to the one in Applications.)

- **The Google client** is written to `app/Sources/Secrets.swift`, which git ignores. Once that
  file exists you can leave out the two variables. To get a client: in the
  [Google Cloud Console](https://console.cloud.google.com) create a project, enable the
  **Google Drive API**, set up the **Google Auth Platform** (Audience: External; publish it, or
  add yourself as a test user), then **Clients → Create client → Desktop app**.

### Tests

GitHub runs all of these for every pull request (`.github/workflows/check.yml`). None of them
needs a Google account: they use a small stand-in for Google Drive.

| What | How |
|---|---|
| **The engine**, on any OS | `cd engine && go test -race -tags nofuse -skip TestSimulated .` |
| **Streaming**: a player watches, seeks and pauses on four kinds of internet line, in simulated time. It reports how long starts and seeks take and how much it buffers, and fails when that gets worse. | `cd engine && go test -v -tags nofuse -run TestSimulated .` |
| **A drive that is really mounted**, on macOS with FUSE-T or Linux with `libfuse-dev` | `cd engine && go test -v -run 'TestMountedDrive\|TestEngineWaitsForSignIn\|TestCopyIntoDrive' .` |
| **The app**: installs it with two pretend accounts, checks opening, undo, uploads and changes while a film is open, and takes pictures of its windows. Only for a Mac without ISA Mount, such as GitHub's. | `bash app/checks/try.sh` |

## 7. Troubleshooting

| Problem | Fix |
|---|---|
| "ISA Mount can't be opened" | Right-click → **Open → Open**, or **System Settings → Privacy & Security → Open Anyway**. |
| Orange banner "Move ISA Mount to Applications" | Drag it into Applications and open it from there. |
| Icon shows **!** | Menu bar → **Sign in again…** |
| "Waiting for Google Drive…" | The Mac is offline or Google can't be reached. The drive appears by itself once it can. |
| Folder empty or not mounted | Menu bar → **Restart**. Then **Show log** and look at the last lines. |
| An item is missing in Finder | **Accounts & Settings** says why next to it: it was deleted on Drive, for example, or isn't shared with that account any more. |
| "Your changes are saved. The drive picks them up when it's free" | A file is open or a zip is being unpacked. Close it, or click **Restart now**. |
| "Google hasn't verified this app" | Expected: **Advanced → Go to GDriveMount → Allow**. |
| A file copied with Finder isn't on Google Drive | Look under **Transfers**: it may still be going up, or the drive may be full. |
| A video buffers | Click **Optimize IINA**; in Movist turn off seek-bar thumbnails; check nothing else is using your bandwidth. |

## 8. Project layout

| Path | What |
|---|---|
| `app/Sources/` | The SwiftUI app. `ISAMountApp.swift` (scenes), `AppState.swift` (state and actions), `GoogleAuth.swift` (sign-in), `DriveAPI.swift` / `DriveFiles.swift` (Drive API), `Engine.swift` (launchd agent, status, refresh, unzip jobs, FUSE-T), `FileBrowser.swift` + `BrowserStore.swift` (the file browser), `Uploads.swift` (the upload queue), `Transfers.swift`, `Keeps.swift`, `Watching.swift`, `Sharing.swift`, `Storage.swift`, `AutoUpload.swift` (a page or panel each), `MainWindow.swift` / `Browser.swift` / `MenuPanel.swift` (setup, settings, menu bar), `LegacyNames.swift` (moves an older install's files over) |
| `app/Info.plist`, `app/tools/makeicon.swift` | App metadata; `makeicon.swift` renders `docs/images/icon.svg` (the one source of the app icon) at build time |
| `app/checks/` | The app's checks and `try.sh`, which runs them on a spare Mac |
| `engine/` | The streaming engine (Go). `engine.go` (blocks, streams, scheduler, cache), `drive.go` (Google API), `tree.go` (folders, rename/move/trash), `fs.go` (FUSE), `uploads.go` (files copied in with Finder), `keep.go` (files kept on the Mac), `unzip.go` and `pack.go` (unzip, zip, copy between accounts), `limit.go` (speed limit), `control.go` (`/status` and the other addresses on 127.0.0.1:5574), `accounts.go`, `config.go`, `main.go` (starting, mounting, stopping). Tests: `sim_test.go` (the streaming simulator), `e2e_test.go` (a mounted drive), `cloud_test.go` (the stand-in for Google Drive) |
| `.github/workflows/check.yml` | Runs all the tests on Linux and on a Mac for every pull request |
| `build.sh` | Builds the app and the DMG |
| `docs/images/` | The app icon (`icon.svg`) and the diagrams in this README |
| `skill/isa-mount/` | A Claude Code skill: everything learned building ISA Mount, with test scripts (IINA seek test, player simulator, window check) |

---

<sub>ISA Mount is a personal project and isn't affiliated with Google. Google Drive is a trademark of Google LLC.</sub>
