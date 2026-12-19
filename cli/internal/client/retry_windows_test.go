package client

import (
	"net"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRetryWindowsSocketErrors(t *testing.T) {
	for _, code := range []error{windows.WSAECONNRESET, windows.WSAECONNABORTED, windows.WSAETIMEDOUT, windows.WSAEACCES} {
		_, ok := retryDelay(nil, nil, &net.OpError{Op: "read", Net: "tcp", Err: code})
		if ok != (code != windows.WSAEACCES) {
			t.Errorf("retry for %v: %t", code, ok)
		}
	}
}
