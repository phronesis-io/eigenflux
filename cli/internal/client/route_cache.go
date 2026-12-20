package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const routeCacheName = "network-route.json"

type routeCacheEntry struct {
	Network    string `json:"network"`
	Host       string `json:"host"`
	MeasuredAt int64  `json:"measured_at"`
}

// Fingerprint the local path without sending a network request or persisting
// addresses, interface names or proxy credentials.
func routeNetworkKey() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var addresses []string
	for _, iface := range interfaces {
		if iface.Flags&(net.FlagUp|net.FlagLoopback) != net.FlagUp {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return ""
		}
		for _, addr := range addrs {
			if ip, ok := addr.(*net.IPNet); ok && ip.IP.IsGlobalUnicast() {
				addresses = append(addresses, iface.Name+":"+addr.String())
			}
		}
	}
	return routeKeyForAddresses(addresses)
}

func routeKeyForAddresses(addresses []string) string {
	if len(addresses) == 0 {
		return ""
	}
	addresses = slices.Clone(addresses)
	slices.Sort(addresses)
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		addresses = append(addresses, os.Getenv(name))
	}
	sum := sha256.Sum256([]byte(strings.Join(addresses, "\x00")))
	return hex.EncodeToString(sum[:])
}

// A stale choice may break a tie after a new probe. Never reuse it directly.
func readRouteCache(dir, key string, now time.Time) (string, bool) {
	if dir == "" || key == "" {
		return "", false
	}
	path := filepath.Join(dir, routeCacheName)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > 1024 {
		return "", false
	}
	data, err := os.ReadFile(path)
	var entry routeCacheEntry
	if err != nil || json.Unmarshal(data, &entry) != nil || entry.Network != key ||
		(entry.Host != registrationPrimary && entry.Host != registrationMirror) {
		return "", false
	}
	age := now.Sub(time.UnixMilli(entry.MeasuredAt))
	if age < 0 || age >= 30*time.Minute {
		return "", false
	}
	return entry.Host, age < 5*time.Minute
}

func writeRouteCache(dir, key, host string, now time.Time) {
	if dir == "" || key == "" || (host != registrationPrimary && host != registrationMirror) {
		return
	}
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".network-route-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(routeCacheEntry{Network: key, Host: host, MeasuredAt: now.UnixMilli()})
	if f.Close() == nil && err == nil {
		_ = os.Rename(f.Name(), filepath.Join(dir, routeCacheName))
	}
}

func clearRouteCache(dir string) {
	if dir != "" {
		_ = os.Remove(filepath.Join(dir, routeCacheName))
	}
}
