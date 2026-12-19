//go:build !windows

package client

func windowsConnectionLost(error) bool { return false }
