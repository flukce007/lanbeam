package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

type Config struct {
	mu         sync.RWMutex
	path       string
	DestDir    string `json:"destDir"`
	Port       int    `json:"port"`
	DeviceName string `json:"deviceName"`
}

func DefaultDestDir() string {
	home := os.Getenv("USERPROFILE")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		dir := filepath.Join(home, "Downloads", "LanBeam")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return dir
		}
	}
	wd, _ := os.Getwd()
	dir := filepath.Join(wd, "LanBeam")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func Load(configPath string, overridePort int, overrideDest string) *Config {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "Windows-PC"
	}
	cfg := &Config{
		path:       configPath,
		DestDir:    DefaultDestDir(),
		Port:       8765,
		DeviceName: hostname,
	}

	hadConfig := false
	if data, err := os.ReadFile(configPath); err == nil {
		if json.Unmarshal(data, cfg) == nil {
			hadConfig = true
		}
	}

	overridden := false
	if overridePort > 0 {
		cfg.Port = overridePort
		overridden = true
	}
	if overrideDest != "" {
		cfg.DestDir = overrideDest
		overridden = true
	}

	// Verify DestDir exists; fallback if external drive was unplugged
	if st, err := os.Stat(cfg.DestDir); err != nil || !st.IsDir() {
		cfg.DestDir = DefaultDestDir()
	}

	if !hadConfig && !overridden {
		_ = cfg.Save()
	}
	return cfg
}

func (c *Config) GetDestDir() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.DestDir
}

func (c *Config) SetDestDir(dir string) error {
	clean := filepath.Clean(dir)
	if err := os.MkdirAll(clean, 0o755); err != nil {
		return err
	}
	c.mu.Lock()
	c.DestDir = clean
	c.mu.Unlock()
	return c.Save()
}

func (c *Config) GetPort() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Port
}

func (c *Config) GetDeviceName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.DeviceName
}

func (c *Config) Save() error {
	c.mu.RLock()
	data, err := json.MarshalIndent(struct {
		DestDir    string `json:"destDir"`
		Port       int    `json:"port"`
		DeviceName string `json:"deviceName"`
	}{
		DestDir:    c.DestDir,
		Port:       c.Port,
		DeviceName: c.DeviceName,
	}, "", "  ")
	p := c.path
	c.mu.RUnlock()
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}
