package client

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestRouteNetworkKey(t *testing.T) {
	const a, b = "en0:192.0.2.7/24", "utun1:2001:db8::1/64"
	t.Setenv("HTTPS_PROXY", "http://user:secret@proxy.test")
	t.Setenv("NO_PROXY", "")
	key := routeKeyForAddresses([]string{a, b})
	if key == "" || key != routeKeyForAddresses([]string{b, a}) ||
		key == routeKeyForAddresses([]string{a}) || routeKeyForAddresses(nil) != "" {
		t.Fatal("network key must be stable across reordering and reflect active interfaces")
	}
	t.Setenv("NO_PROXY", "eigenflux.net")
	if key == routeKeyForAddresses([]string{a, b}) {
		t.Fatal("proxy bypass change did not invalidate key")
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	if key == routeKeyForAddresses([]string{a, b}) {
		t.Fatal("proxy change did not invalidate key")
	}
}

func TestRouteCache(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://user:secret@proxy.test")
	key := routeKeyForAddresses([]string{"en0:192.0.2.7/24"})
	dir := filepath.Join(t.TempDir(), "server")
	path := filepath.Join(dir, routeCacheName)
	now := time.Unix(1700000000, 0)
	check := func(network string, age time.Duration, want string, fresh bool) {
		t.Helper()
		host, ok := readRouteCache(dir, network, now.Add(age))
		if host != want || ok != fresh {
			t.Fatalf("age %v: got (%q, %t), want (%q, %t)", age, host, ok, want, fresh)
		}
	}
	writeRouteCache(dir, key, registrationMirror, now)
	check(key, 5*time.Minute-time.Millisecond, registrationMirror, true)
	check(key, 5*time.Minute, registrationMirror, false)
	check(key, 30*time.Minute-time.Millisecond, registrationMirror, false)
	check(key, 30*time.Minute, "", false)
	check(key, -time.Second, "", false)
	check("changed", 0, "", false)
	check("", 0, "", false)
	writeRouteCache(dir, key, registrationPrimary, now)
	writeRouteCache(path, key, registrationMirror, now) // file instead of a directory
	writeRouteCache(dir, key, "attacker.test", now)
	writeRouteCache(dir, "", registrationMirror, now)
	check(key, 0, registrationPrimary, true)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("cache permissions = %v", info.Mode())
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("secret")) || bytes.Contains(data, []byte("192.0.2.7")) {
		t.Fatalf("cache unreadable or contained sensitive values: %v", err)
	}
	tampered := bytes.Replace(data, []byte(registrationPrimary), []byte("attacker.test"), 1)
	for _, invalid := range [][]byte{tampered, []byte("invalid json"), append(data, bytes.Repeat([]byte(" "), 1024)...)} {
		if err := os.WriteFile(path, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		check(key, 0, "", false)
	}
	writeRouteCache(dir, key, registrationMirror, now)
	clearRouteCache(dir)
	check(key, 0, "", false)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Fatalf("cache cleanup left files: %v, %v", entries, err)
	}
}
