package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"syscall"
)

// Config is written by the ISA Mount app (config.json, mode 600).
type Config struct {
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret"`
	TokenFile    string    `json:"token_file"` // before multiple accounts: the only account's token
	Accounts     []Account `json:"accounts"`
	Mounts       []Mount   `json:"mounts"`
	CacheMaxGB   int64     `json:"cache_max_gb"` // 0 = automatic (25% of free disk, 20–150 GB)
	AheadMB      int64     `json:"ahead_mb"`     // 0 = 1024
	Workers      int       `json:"workers"`      // 0 = 8
	LimitMB      int64     `json:"limit_mb"`     // speed limit for transfers, each way; 0 = none
}

// Account is one signed-in Google account.
type Account struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	TokenFile string `json:"token_file"` // JSON file holding {"refresh_token": "..."}
	CanWrite  bool   `json:"can_write"`  // signed in with full Drive access

	refresh string
}

// Mount is one top-level item under the mount point.
type Mount struct {
	Name    string `json:"name"`    // name shown in Finder
	ID      string `json:"id"`      // "root" (My Drive), a Shared Drive ID, a folder or file ID
	Kind    string `json:"kind"`    // "my_drive" | "shared_drive" | "folder" | "file"
	Account string `json:"account"` // Account.ID; empty = the first account

	node *Node // metadata of a "file" item, looked up at start
}

func readRefreshToken(path string) (string, error) {
	tb, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("token: %w (sign in with the ISA Mount app)", err)
	}
	var tok struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(tb, &tok); err != nil || tok.RefreshToken == "" {
		return "", errors.New("token file has no refresh_token (sign in with the ISA Mount app)")
	}
	return tok.RefreshToken, nil
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if c.ClientID == "" {
		return nil, errors.New("config is missing client_id (sign in with the ISA Mount app)")
	}
	if len(c.Accounts) == 0 && c.TokenFile != "" {
		// Config written before multiple accounts: one read-only account.
		c.Accounts = []Account{{ID: "", TokenFile: c.TokenFile}}
	}
	if len(c.Accounts) == 0 {
		return nil, errors.New("no Google account (sign in with the ISA Mount app)")
	}
	var ok []Account
	for _, a := range c.Accounts {
		rt, err := readRefreshToken(a.TokenFile)
		if err != nil {
			log.Printf("account %s: %v", a.label(), err)
			continue
		}
		a.refresh = rt
		ok = append(ok, a)
	}
	if len(ok) == 0 {
		return nil, errors.New("no usable Google account (sign in with the ISA Mount app)")
	}
	// Mounts without an account belong to the first one in the config.
	first := c.Accounts[0].ID
	for i := range c.Mounts {
		if c.Mounts[i].Account == "" {
			c.Mounts[i].Account = first
		}
	}
	c.Accounts = ok
	if c.AheadMB <= 0 {
		c.AheadMB = 1024
	}
	if c.Workers <= 0 {
		c.Workers = 8
	}
	return &c, nil
}

func (a Account) label() string {
	if a.Email != "" {
		return a.Email
	}
	if a.ID != "" {
		return a.ID
	}
	return "Google account"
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
