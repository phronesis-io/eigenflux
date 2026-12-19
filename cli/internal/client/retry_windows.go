package client

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

func windowsConnectionLost(err error) bool {
	return errors.Is(err, syscall.WSAECONNABORTED) || errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, windows.WSAETIMEDOUT)
}
