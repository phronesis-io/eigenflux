package desktopnotify

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestWindowsHelperResultSeparatesStatusAndFailure(t *testing.T) {
	for _, tc := range []struct {
		output string
		err    error
		want   string
	}{
		{"accepted\r\n", nil, ""},
		{"registered", nil, ErrPendingFirstNotification.Error()},
		{"permission_denied", errors.New("exit status 1"), ErrPermission.Error()},
		{"setup_required", errors.New("exit status 1"), "desktop notifications need initial setup"},
		{"setting_unavailable", errors.New("exit status 1"), errWindowsSettingUnavailable.Error()},
		{"notification_failed:setting_read:0x80004005", errors.New("exit status 1"), "Windows notification helper failed (stage=setting_read, HRESULT=0x80004005)"},
		{"notification_failed:toast_show:0x80070005", errors.New("exit status 1"), "Windows notification helper failed (stage=toast_show, HRESULT=0x80070005)"},
		{"accepted", errors.New("exit status 1"), "Windows notification helper failed (check PowerShell availability and policy): exit status 1"},
	} {
		err := windowsHelperResult([]byte(tc.output), tc.err)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Fatalf("%q: got %q, want %q", tc.output, got, tc.want)
		}
		if tc.output == "setting_unavailable" && errors.Is(err, ErrPermission) {
			t.Fatal("unknown setting became a permission denial")
		}
	}
}

func TestWindowsHelperResultRejectsUntrustedDiagnostics(t *testing.T) {
	for _, output := range []string{
		"notification_failed:token=secret:0x80004005",
		"notification_failed:setting_read:token=secret",
		"notification_failed:setting_read:0x80004005:token=secret",
		"notification_failed:setting_read:0x80004005\nhttps://example.com/?token=secret",
		"private exception token=secret",
	} {
		err := windowsHelperResult([]byte(output), errors.New("exit status 1"))
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "example.com") {
			t.Fatalf("unsafe diagnostics: %v", err)
		}
	}
}

func TestWindowsHelperFallbackRetriesOnlyPreShowFailures(t *testing.T) {
	for _, tc := range []struct {
		output string
		retry  bool
	}{
		{"setting_unavailable", true},
		{"setup_required", true},
		{"notification_failed:setting_read:0x80004005", true},
		{"notification_failed:toast_create:0x80004005", true},
		{"notification_failed:toast_show:0x80070005", false},
		{"unexpected output", false},
	} {
		err := windowsHelperResult([]byte(tc.output), errors.New("exit status 1"))
		if got := DefinitelyNotSubmitted(err); got != tc.retry {
			t.Errorf("%s: retry = %v, want %v", tc.output, got, tc.retry)
		}
	}
	if DefinitelyNotSubmitted(context.DeadlineExceeded) {
		t.Fatal("timeout does not establish whether Windows received the toast")
	}
}
