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
	app := home + "/Library/Application Support/StreamMount"
	confPath := flag.String("config", app+"/config.json", "config written by the StreamMount app")
	mnt := flag.String("mount", home+"/StreamMount", "mount point")
	cacheDir := flag.String("cache", home+"/Library/Caches/StreamMount/blocks", "cache directory (wiped on start)")
	statusAddr := flag.String("status", "127.0.0.1:5574", "status HTTP address (empty to disable)")
	fuseOpts := flag.String("o", "", "extra comma-separated FUSE options")
	ttl := flag.Duration("dir-ttl", 60*time.Second, "how long folder listings are trusted")
	flag.Parse()
	log.SetFlags(log.LstdFlags)

	cfg, refresh, err := loadConfig(*confPath)
	if err != nil {
		log.Fatalf("cannot start: %v", err)
	}
	if len(cfg.Mounts) == 0 {
		log.Fatalf("cannot start: no drives or folders selected (add one in the StreamMount app)")
	}
	d := NewDrive(cfg.ClientID, cfg.ClientSecret, refresh)

	// Fail fast on a bad login; wait a while for the network after boot.
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err = d.List(ctx, cfg.Mounts[0].ID)
		cancel()
		if err == nil {
			break
		}
		if isFatal(err) {
			log.Fatalf("cannot list drive: %v", err) // the app shows "sign in again" on invalid_grant
		}
		if attempt >= 20 {
			log.Fatalf("cannot list drive: %v", err)
		}
		log.Printf("waiting for drive (%v)", err)
		time.Sleep(3 * time.Second)
	}

	cacheGB := cfg.CacheMaxGB
	if cacheGB <= 0 {
		cacheGB = autoCacheGB(home)
	}
	e, err := NewEngine(d, *cacheDir, cfg.AheadMB<<20, cacheGB<<30, cfg.Workers)
	if err != nil {
		log.Fatal(err)
	}
	t := NewTree(d, cfg.Mounts, *ttl)

	if *statusAddr != "" {
		go func() {
			http.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				enc.Encode(e.Status())
			})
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
	log.Printf("streammount: mounting %d item(s) at %s: %s (cache %d GB, read-ahead %d MB, %d workers)",
		len(cfg.Mounts), *mnt, strings.Join(names, ", "), cacheGB, cfg.AheadMB, cfg.Workers)
	if !mount(e, t, *mnt, opts) {
		log.Fatal("mount failed")
	}
	log.Printf("unmounted")
}
