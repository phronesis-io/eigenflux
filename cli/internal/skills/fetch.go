package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/client"
)

// errNoNetwork signals that no trusted manifest could be fetched.
var errNoNetwork = errors.New("skills sync: remote unavailable")

const fetchTimeout = 30 * time.Second

var remoteSkillName = regexp.MustCompile(`^ef-[a-z0-9][a-z0-9-]{0,62}$`)

func httpClient(opts SyncOptions) *http.Client {
	if opts.HTTPClient != nil {
		return opts.HTTPClient
	}
	return &http.Client{Timeout: fetchTimeout}
}

func (opts SyncOptions) downloadBudget() *client.RetryBudget {
	if !opts.RetryDownloads {
		return nil
	}
	return &client.RetryBudget{OnRetry: opts.OnRetry}
}

// fetchManifest pulls ONLY the small manifest.json (the cheap freshness check),
// trying the CLI-independent skills/latest path first and falling back to
// cli/latest for back-compat. Skills are published under their own path so a
// skill edit is a `release-skills` (upload), not a CLI republish — the manifest
// `revision` (not the CLI version) decides whether the tarball needs pulling.
// Empty/garbage manifests are rejected so a truncated CDN response can never
// drive a swap that wipes the user's skills.
func fetchManifest(opts SyncOptions) (m *Manifest, dirURL, source string, err error) {
	budget := opts.downloadBudget()
	base := strings.TrimRight(opts.cdnBase(), "/")
	candidates := []struct{ path, source string }{
		{base + "/skills/latest", "skills/latest"},
		{base + "/cli/latest", "cli/latest"}, // back-compat with the initial layout
	}
	var lastErr error
	for _, c := range candidates {
		if budget != nil && budget.Exhausted() {
			break
		}
		manBytes, status, e := opts.httpGet(budget, c.path+"/"+RemoteManifest)
		if e != nil {
			lastErr = e
			// Keep the original background fallback. Foreground retries share
			// one budget and must not bypass a denial or a rate limit.
			if budget == nil || status == http.StatusNotFound || status == http.StatusGone {
				continue
			}
			break
		}
		var man Manifest
		if e := json.Unmarshal(manBytes, &man); e != nil {
			lastErr = fmt.Errorf("parse manifest: %w", e)
			continue
		}
		if e := validateRemoteManifest(&man); e != nil {
			lastErr = e
			continue
		}
		if e := verifyManifestSignature(&man); e != nil {
			lastErr = e
			continue
		}
		return &man, c.path, c.source, nil
	}
	if lastErr == nil {
		lastErr = errNoNetwork
	}
	return nil, "", "", fmt.Errorf("%w: %w", errNoNetwork, lastErr)
}

// fetchTarball downloads the bundle from the same directory the manifest came
// from. Only called when the revision changed, so the big download is skipped
// when skills are already current.
//
// The revision rides as a cache-busting query (?rev=): skills/latest is a
// mutable path behind a CDN, and an edge can serve a fresh manifest with a
// STALE cached tarball — the checksum then mismatches and sync keeps local
// forever. Keying the tarball URL by the manifest's revision makes the pair
// consistent: a new revision is a new cache key, so the edge must refetch.
func fetchTarball(opts SyncOptions, dirURL, revision string) ([]byte, error) {
	url := dirURL + "/" + TarName
	if revision != "" {
		url += "?rev=" + revision
	}
	budget := opts.downloadBudget()
	tarGz, _, err := opts.httpGet(budget, url)
	if err != nil {
		return nil, err
	}
	if len(tarGz) == 0 {
		return nil, fmt.Errorf("empty tarball at %s", dirURL)
	}
	return tarGz, nil
}

// validateRemoteManifest refuses a manifest that would, if applied, leave the
// user with zero or malformed skills. This is the guard against CDN edge
// truncation silently clearing skills.
func validateRemoteManifest(m *Manifest) error {
	if m.Sequence == 0 {
		return fmt.Errorf("manifest missing sequence")
	}
	if strings.TrimSpace(m.KeyID) == "" || strings.TrimSpace(m.Signature) == "" {
		return fmt.Errorf("manifest missing signature metadata")
	}
	// revision is the freshness key — a manifest without one can never satisfy
	// the short-circuit and would force a tarball download on every sync.
	if strings.TrimSpace(m.Revision) == "" {
		return fmt.Errorf("manifest missing revision")
	}
	if len(m.Skills) == 0 {
		return fmt.Errorf("manifest has no skills")
	}
	if len(m.Skills) > 64 {
		return fmt.Errorf("manifest has too many skills")
	}
	if !validSHA256(m.TarSHA256) {
		return fmt.Errorf("manifest has invalid tar_sha256")
	}
	seen := make(map[string]struct{}, len(m.Skills))
	for _, s := range m.Skills {
		if !remoteSkillName.MatchString(s.Name) || s.Name == "ef-localdev" || !validSHA256(s.SHA256) {
			return fmt.Errorf("manifest entry missing name/sha256")
		}
		if _, exists := seen[s.Name]; exists {
			return fmt.Errorf("manifest contains duplicate skill %q", s.Name)
		}
		seen[s.Name] = struct{}{}
	}
	return nil
}

func validSHA256(value string) bool {
	value = strings.TrimSpace(value)
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

func (opts SyncOptions) httpGet(budget *client.RetryBudget, url string) ([]byte, int, error) {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	if opts.CLIVersion != "" {
		req.Header.Set("X-Client-CLI-Version", opts.CLIVersion)
	}
	resp, data, err := budget.Get(httpClient(opts), req, 32<<20)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

// verifyTarSHA checks the whole-archive checksum against the manifest's
// tar_sha256 (when present). Cheap defense against transport corruption /
// whole-archive substitution; per-skill verification still runs after extract.
func verifyTarSHA(tarGz []byte, want string) error {
	want = strings.TrimSpace(want)
	if want == "" {
		return nil // older manifest without tar_sha256: rely on per-skill verify
	}
	sum := sha256.Sum256(tarGz)
	got := hex.EncodeToString(sum[:])
	if got != want {
		return fmt.Errorf("tarball sha256 mismatch: got %s want %s", got, want)
	}
	return nil
}
