//go:build !nofuse

package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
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
	statusAddr := flag.String("status", "127.0.0.1:5574", "status HTTP address (empty to disable)")
	fuseOpts := flag.String("o", "", "extra comma-separated FUSE options")
	ttl := flag.Duration("dir-ttl", 60*time.Second, "how long folder listings are trusted")
	flag.Parse()
	log.SetFlags(log.LstdFlags)

	cfg, err := loadConfig(*confPath)
	if err != nil {
		log.Fatalf("cannot start: %v", err)
	}
	if len(cfg.Mounts) == 0 {
		log.Fatalf("cannot start: no drives or folders selected (add one in the ISA Mount app)")
	}
	drives := map[string]*Drive{}
	backends := map[string]*Backend{}
	writable := false
	for _, a := range cfg.Accounts {
		d := NewDrive(cfg.ClientID, cfg.ClientSecret, a.refresh)
		drives[a.ID] = d
		backends[a.ID] = &Backend{Lister: d, W: d, CanWrite: a.CanWrite}
		writable = writable || a.CanWrite
	}

	// Check each account once: fail fast when every login is bad, wait a
	// while for the network after boot, and keep going with the accounts that
	// work when only some do (the app shows which one needs signing in again).
	health := newAccountHealth(cfg.Accounts)
	pending := append([]Account{}, cfg.Accounts...)
	for attempt := 1; len(pending) > 0; attempt++ {
		var retry []Account
		var lastErr error
		for _, a := range pending {
			probe := ""
			for _, m := range cfg.Mounts {
				if m.Account == a.ID && m.Kind != "file" {
					probe = m.ID
					break
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if probe != "" {
				_, err = drives[a.ID].List(ctx, probe)
			} else {
				_, err = drives[a.ID].realID(ctx, "root")
			}
			cancel()
			switch {
			case err == nil:
				health.set(a.ID, nil)
			case isFatal(err):
				log.Printf("account %s: cannot list drive: %v", a.label(), err)
				health.set(a.ID, err)
			default:
				retry = append(retry, a)
				lastErr = err
			}
		}
		pending = retry
		if len(pending) == 0 {
			break
		}
		if attempt >= 20 {
			for _, a := range pending {
				health.set(a.ID, lastErr)
			}
			break
		}
		log.Printf("waiting for drive (%v)", lastErr)
		time.Sleep(3 * time.Second)
	}
	if !health.anyOK() {
		// the app shows "sign in again" on invalid_grant
		log.Fatalf("cannot list drive: %v", health.firstErr())
	}

	// Items that are single files need their size before they can be shown.
	for i, m := range cfg.Mounts {
		if m.Kind != "file" || drives[m.Account] == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		n, err := drives[m.Account].Get(ctx, m.ID)
		cancel()
		if err != nil {
			log.Printf("file %s: %v", m.Name, err)
			continue
		}
		cfg.Mounts[i].node = n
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

	if *statusAddr != "" {
		go func() {
			http.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				st := e.Status()
				st.Accounts = health.list()
				st.Listings = t.Listings.Load()
				enc.Encode(st)
			})
			// The app calls this from its Refresh button and after it changes
			// something on Drive itself (the built-in file browser).
			http.HandleFunc("/refresh", func(w http.ResponseWriter, r *http.Request) {
				t.Refresh()
				w.Write([]byte("ok\n"))
			})
			NewUnzipper(func(acct string) zipDrive {
				if d := drives[acct]; d != nil {
					return d
				}
				return nil
			}, t.Refresh).handle(http.DefaultServeMux)
			log.Printf("status: %v", http.ListenAndServe(*statusAddr, nil))
		}()
	}

	var opts []string
	if *fuseOpts != "" {
		opts = strings.Split(*fuseOpts, ",")
	}
	os.MkdirAll(*mnt, 0o755)
	names := make([]string, 0, len(cfg.Mounts))
	for _, m := range cfg.Mounts {
		names = append(names, m.Name)
	}
	log.Printf("isa-mount: mounting %d item(s) at %s: %s (cache %d GB, read-ahead %d MB, %d workers)",
		len(cfg.Mounts), *mnt, strings.Join(names, ", "), cacheGB, cfg.AheadMB, cfg.Workers)
	if !mount(e, t, writable, *mnt, opts) {
		log.Fatal("mount failed")
	}
	log.Printf("unmounted")
}
