package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
)

// Config is written by the StreamMount app (config.json, mode 600).
type Config struct {
	ClientID     string  `json:"client_id"`
	ClientSecret string  `json:"client_secret"`
	TokenFile    string  `json:"token_file"` // JSON file holding {"refresh_token": "..."}
	Mounts       []Mount `json:"mounts"`
	CacheMaxGB   int64   `json:"cache_max_gb"` // 0 = automatic (25% of free disk, 20–150 GB)
	AheadMB      int64   `json:"ahead_mb"`     // 0 = 1024
	Workers      int     `json:"workers"`      // 0 = 8
}

// Mount is one top-level folder under the mount point.
type Mount struct {
	Name string `json:"name"` // folder name shown in Finder
	ID   string `json:"id"`   // "root" (My Drive), a Shared Drive ID, or a folder ID
	Kind string `json:"kind"` // "my_drive" | "shared_drive" | "folder" (informational)
}

func loadConfig(path string) (*Config, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, "", fmt.Errorf("config %s: %w", path, err)
	}
	if c.ClientID == "" || c.TokenFile == "" {
		return nil, "", errors.New("config is missing client_id or token_file (sign in with the StreamMount app)")
	}
	tb, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return nil, "", fmt.Errorf("token: %w (sign in with the StreamMount app)", err)
	}
	var tok struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(tb, &tok); err != nil || tok.RefreshToken == "" {
		return nil, "", errors.New("token file has no refresh_token (sign in with the StreamMount app)")
	}
	if c.AheadMB <= 0 {
		c.AheadMB = 1024
	}
	if c.Workers <= 0 {
		c.Workers = 8
	}
	return &c, tok.RefreshToken, nil
}

// autoCacheGB: 25% of free space at path, clamped to [20, 150] GB.
func autoCacheGB(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 50
	}
	free := int64(st.Bavail) * int64(st.Bsize) >> 30
	return max(20, min(150, free/4))
}
