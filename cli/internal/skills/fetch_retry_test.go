package skills

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
)

func TestSyncRetriesOnlyTheFailedDownload(t *testing.T) {
	src := stageSkills(t, map[string]map[string]string{"ef-broadcast": {"SKILL.md": "content"}})
	bundle, manifest := serveBundle(t, "1.0.0", src, []string{"ef-broadcast"})
	opts := syncOpts(filepath.Join(t.TempDir(), "skills"), "1.0.0", bundle.URL, nil)
	synctest.Test(t, func(t *testing.T) {
		var current, legacy, archives int
		var retries []int
		opts.RetryDownloads = true
		opts.OnRetry = func(n int) { retries = append(retries, n) }
		opts.HTTPClient = &http.Client{Transport: syncTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.Header.Get("X-Client-CLI-Version") != opts.CLIVersion {
				t.Fatal("retry changed download method or CLI metadata")
			}
			switch r.URL.Path {
			case "/skills/latest/manifest.json":
				current++
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			case "/cli/latest/manifest.json":
				legacy++
				if legacy < 3 {
					return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
				}
			case "/cli/latest/skills.tar.gz":
				archives++
				if r.URL.Query().Get("rev") != manifest.Revision {
					t.Fatal("retry changed the requested archive revision")
				}
				if archives < 4 {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
			default:
				t.Fatalf("unexpected download: %s", r.URL)
			}
			w := httptest.NewRecorder()
			bundle.Config.Handler.ServeHTTP(w, r)
			return w.Result(), nil
		})}
		result, err := Sync(opts)
		if err != nil || !result.VerifiedManifest || !result.Atomic || result.Source != "cli/latest" {
			t.Fatalf("signed install after retries: %+v, %v", result, err)
		}
		if current != 1 || legacy != 3 || archives != 4 || len(retries) < 3 || !slices.Equal(retries[len(retries)-3:], []int{1, 2, 3}) {
			t.Fatalf("current=%d legacy=%d archives=%d retries=%v", current, legacy, archives, retries)
		}
	})
}

func TestManifestFallbackSharesRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		first, wantCurrent, wantLegacy int
	}{
		{"gateway", 502, 4, 0},
		{"background", 503, 1, 1},
		{"legacy path", 410, 1, 3},
		{"rate limit beyond deadline", 429, 1, 0},
		{"access denied", 403, 1, 0},
		{"invalid manifest", 200, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var current, legacy int
				opts := SyncOptions{RetryDownloads: tc.name != "background", HTTPClient: &http.Client{Transport: syncTestTransport(func(r *http.Request) (*http.Response, error) {
					code := tc.first
					if r.URL.Path == "/skills/latest/manifest.json" {
						current++
					} else {
						legacy++
						code = 503
					}
					resp := &http.Response{StatusCode: code, Body: http.NoBody}
					if code == 429 {
						resp.Header = http.Header{"Retry-After": {"60"}}
					}
					return resp, nil
				})}}
				_, _, _, err := fetchManifest(opts)
				if !errors.Is(err, errNoNetwork) || current != tc.wantCurrent || legacy != tc.wantLegacy {
					t.Fatalf("current=%d legacy=%d err=%v", current, legacy, err)
				}
			})
		})
	}
}

func TestManifestCancellationStopsFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	opts := SyncOptions{RetryDownloads: true, Context: ctx, HTTPClient: &http.Client{Transport: syncTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, r.Context().Err()
	})}}
	_, _, _, err := fetchManifest(opts)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
