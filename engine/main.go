//go:build !nofuse

package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

func onSignal(fn func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-ch
		log.Printf("signal received, unmounting")
		fn()
	}()
}

func main() {
	home, _ := os.UserHomeDir()
	app := home + "/Library/Application Support/ISA Mount"
	confPath := flag.String("config", app+"/config.json", "config written by the ISA Mount app")
	mnt := flag.String("mount", home+"/ISA Mount", "mount point")
	cacheDir := flag.String("cache", home+"/Library/Caches/ISA Mount/blocks", "cache directory (wiped on start)")
	upDir := flag.String("uploads", app+"/Uploads", "where files copied into the drive wait to go up")
	keepDir := flag.String("keep", app+"/On This Mac", "where files kept on this Mac are")
	statusAddr := flag.String("status", "127.0.0.1:5574", "status HTTP address (empty to disable)")
	fuseOpts := flag.String("o", "", "extra comma-separated FUSE options")
	ttl := flag.Duration("dir-ttl", 60*time.Second, "how long folder listings are trusted")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	log.SetFlags(log.LstdFlags)
	if *showVersion {
		println(version)
		return
	}

	cfg, err := loadConfig(*confPath)
	if err != nil {
		log.Fatalf("cannot start: %v", err)
	}
	if len(cfg.Mounts) == 0 {
		log.Fatalf("cannot start: no drives or folders selected (add one in the ISA Mount app)")
	}
	health := newAccountHealth(cfg.Accounts)
	ctl := newControl(health)
	ctl.setLimit(cfg.LimitMB)
	drives := map[string]*Drive{}
	backends := map[string]*Backend{}
	writable := false
	for _, a := range cfg.Accounts {
		d := NewDrive(cfg.ClientID, cfg.ClientSecret, a.refresh, func(err error) { health.signIn(a.ID, err) })
		drives[a.ID] = d
		backends[a.ID] = &Backend{Lister: d, W: d, CanWrite: a.CanWrite}
		writable = writable || a.CanWrite
	}
	ctl.keeps = NewKeeps(*keepDir, func(acct string) keepDrive {
		if d := drives[acct]; d != nil {
			return d
		}
		return nil
	}, ctl.down)
	ctl.keeps.busy = func() bool { d := ctl.drive.Load(); return d != nil && d.e.Reading() }
	if *statusAddr != "" {
		// Also what keeps two engines from sharing (and wiping) one cache and mount.
		l, err := listen(*statusAddr)
		if err != nil {
			log.Fatalf("cannot start: another copy of the engine is running (%v)", err)
		}
		srv := &http.Server{Handler: ctl.handler(), ReadHeaderTimeout: 5 * time.Second}
		go func() { log.Printf("status: %v", srv.Serve(l)) }()
	}

	ctl.keeps.Load() // not before the address is ours: another engine may be at them
	if !connect(cfg, drives, health, ctl) {
		// Every sign-in is over. Exiting would only make launchd start us again and
		// again; the app shows "sign in again", and restarts us once that's done.
		log.Printf("cannot list drive: every Google account needs signing in again (invalid_grant)")
		ctl.state.Store("sign_in")
		done := make(chan struct{})
		onSignal(func() { close(done) })
		<-done
		return
	}

	// Items that are single files need their size before they can be shown.
	for i, m := range cfg.Mounts {
		if m.Kind == "file" && drives[m.Account] != nil {
			cfg.Mounts[i].node = ctl.checkItem(drives[m.Account], m)
		}
	}

	cacheGB := cfg.CacheMaxGB
	if cacheGB <= 0 {
		cacheGB = autoCacheGB(home)
	}
	e, err := NewEngine(drives, *cacheDir, cfg.AheadMB<<20, cacheGB<<30, cfg.Workers)
	if err != nil {
		log.Fatal(err)
	}
	t := NewTree(backends, cfg.Mounts, *ttl)
	u := NewUnzipper(func(acct string) zipDrive {
		if d := drives[acct]; d != nil {
			return d
		}
		return nil
	}, t.Refresh)
	up := NewUploads(*upDir, func(acct string) uploadDrive {
		if d := drives[acct]; d != nil {
			return d
		}
		return nil
	}, t)
	up.limit = ctl.up
	up.Load()
	ctl.drive.Store(&running{e: e, t: t, u: u, up: up})

	var opts []string
	if *fuseOpts != "" {
		opts = strings.Split(*fuseOpts, ",")
	}
	clearStaleMount(*mnt)
	os.MkdirAll(*mnt, 0o755)
	names := make([]string, 0, len(cfg.Mounts))
	for _, m := range cfg.Mounts {
		names = append(names, m.Name)
	}
	log.Printf("isa-mount %s: mounting %d item(s) at %s: %s (cache %d GB, read-ahead %d MB, %d workers)",
		version, len(cfg.Mounts), *mnt, strings.Join(names, ", "), cacheGB, cfg.AheadMB, cfg.Workers)
	go func() {
		for _, m := range cfg.Mounts {
			if m.Kind != "file" && drives[m.Account] != nil {
				ctl.checkItem(drives[m.Account], m)
			}
		}
	}()
	go func() {
		awaitMount(*mnt)
		ctl.state.Store("mounted")
	}()
	if !mount(e, t, up, writable, *mnt, opts) {
		log.Fatal("mount failed")
	}
	up.Close()
	ctl.keeps.Close()
	e.Close()
	log.Printf("unmounted")
}

// connect checks every account's sign-in. After boot there may be no network yet,
// so it waits for that; but once one account works, the others get only a little
// longer and are left to catch up by themselves (the app shows which one needs
// signing in again). It reports false when none can sign in any more.
func connect(cfg *Config, drives map[string]*Drive, health *accountHealth, ctl *control) bool {
	slow := time.AfterFunc(3*time.Second, func() { ctl.state.CompareAndSwap("starting", "waiting") })
	defer slow.Stop()
	settled := make(chan bool, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		go func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, err := drives[a.ID].realID(ctx, "root")
				cancel()
				health.set(a.ID, err)
				if err == nil || isFatal(err) {
					if err != nil {
						log.Printf("account %s: %v", a.label(), err)
					}
					settled <- err == nil
					return
				}
				log.Printf("account %s: waiting for Google Drive (%v)", a.label(), err)
				time.Sleep(3 * time.Second)
			}
		}()
	}
	var late <-chan time.Time
	for range cfg.Accounts {
		select {
		case ok := <-settled:
			if ok && late == nil {
				late = time.After(10 * time.Second)
			}
		case <-late:
			return true
		}
	}
	return !health.signInNeeded()
}

// listen waits a little for an engine that is just shutting down.
func listen(addr string) (l net.Listener, err error) {
	for range 40 {
		if l, err = net.Listen("tcp", addr); err == nil {
			return l, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, err
}

// awaitMount returns once mnt is a file system of its own. FUSE says it is ready
// earlier: macOS still has to mount what FUSE-T serves.
func awaitMount(mnt string) {
	for {
		var in, out syscall.Stat_t
		if syscall.Stat(mnt, &in) == nil && syscall.Stat(filepath.Dir(mnt), &out) == nil && in.Dev != out.Dev {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// clearStaleMount removes what an engine that crashed left at the mount point;
// macOS would refuse to mount over it.
func clearStaleMount(mnt string) {
	if runtime.GOOS == "darwin" && forceUnmount(mnt) == nil {
		log.Printf("removed a leftover mount at %s", mnt)
	}
}

func forceUnmount(mnt string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if runtime.GOOS == "darwin" {
		return exec.CommandContext(ctx, "/sbin/umount", "-f", mnt).Run()
	}
	return exec.CommandContext(ctx, "fusermount", "-uz", mnt).Run()
}
