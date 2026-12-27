# ISA Mount

A Mac app that shows Google Drive in Finder and streams large videos. Read [skill/isa-mount/SKILL.md](skill/isa-mount/SKILL.md) in full before changing anything: it records the fixes that failed.

- `engine/` is the streaming engine (Go), `app/` the Mac app (SwiftUI).
- Engine tests: `cd engine && go test -tags nofuse -race ./...`
- Build: `bash build.sh`
- Check that no video is playing before restarting the engine or installing.
- **This repository is public.** No keys, sign-in data, personal details or private paths. The generated `Secrets.swift` stays out of git.

## Before you finish

- Run the checks above, give the owner a version to try, say exactly what to test, and stop.
- Update the notes, commit and push only after they say it works.
