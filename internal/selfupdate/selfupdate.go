package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	repo             = "alansikora/codecanary"
	cacheTTL         = 24 * time.Hour
	retryAfter       = time.Hour // between background refreshes that did not land
	checkTimeout     = 3 * time.Second
	upgradeTimeout   = 5 * time.Minute
	maxDownloadBytes = 256 << 20 // 256 MB
	cacheFile        = "version-check.json"
)

// apiBase is the GitHub API, the only host a GitHub token is sent to. A
// variable so tests can point it at a local server.
var apiBase = "https://api.github.com"

// githubTokenEnvVars are read in install.sh's order; the first one set is
// sent to the API, which raises the rate limit from 60 requests an hour per
// IP to the token's own.
var githubTokenEnvVars = []string{"CODECANARY_GITHUB_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"}

// githubToken returns the first of githubTokenEnvVars that is set, and its
// name; both are empty when none is.
func githubToken() (name, token string) {
	for _, name := range githubTokenEnvVars {
		if token := os.Getenv(name); token != "" {
			return name, token
		}
	}
	return "", ""
}

// apiClient sends the API requests. A redirect to another host (port
// included) loses the Authorization header, so the token never leaves
// apiBase's host whatever the API answers.
var apiClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
		}
		return nil
	},
}

// Release represents a GitHub release.
type Release struct {
	TagName string  `json:"tag_name"`
	Assets  []Asset `json:"assets"`
}

// Asset represents a release asset.
type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// versionCache stores the result of a version check.
type versionCache struct {
	LatestVersion string    `json:"latest_version"`
	CheckedAt     time.Time `json:"checked_at"`
	// AttemptedAt is when a background refresh last started, landed or not.
	AttemptedAt time.Time `json:"attempted_at,omitzero"`
}

// fetchRelease fetches a release from GitHub by tag ("latest" or a specific tag).
func fetchRelease(ctx context.Context, tag string) (*Release, error) {
	var url string
	if tag == "" || tag == "latest" {
		url = fmt.Sprintf("%s/repos/%s/releases/latest", apiBase, repo)
	} else {
		url = fmt.Sprintf("%s/repos/%s/releases/tags/%s", apiBase, repo, tag)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	tokenVar, token := githubToken()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp, tokenVar)
	}

	var rel Release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

// apiError explains a failed API response. An exhausted rate limit says
// when it resets and, for an anonymous request, how to send a token.
// tokenVar names the variable the token came from, "" when none was sent.
func apiError(resp *http.Response, tokenVar string) error {
	limited := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests
	if !limited || resp.Header.Get("X-RateLimit-Remaining") != "0" {
		return fmt.Errorf("GitHub API returned %d", resp.StatusCode)
	}
	resets := ""
	if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		resets = fmt.Sprintf("; it resets at %s", time.Unix(reset, 0).Local().Format("15:04"))
	}
	if tokenVar != "" {
		return fmt.Errorf("GitHub API rate limit exhausted for the token in %s%s", tokenVar, resets)
	}
	return fmt.Errorf("GitHub API rate limit exhausted for anonymous requests from this IP (60 an hour)%s. Setting GH_TOKEN avoids it, for example: GH_TOKEN=$(gh auth token) codecanary upgrade", resets)
}

// IsNewer returns true if latest is a newer semver than current.
// Both should be in "vX.Y.Z" or "X.Y.Z" format.
func IsNewer(current, latest string) bool {
	cur := parseSemver(current)
	lat := parseSemver(latest)
	if cur == nil || lat == nil {
		return false
	}
	if lat[0] != cur[0] {
		return lat[0] > cur[0]
	}
	if lat[1] != cur[1] {
		return lat[1] > cur[1]
	}
	return lat[2] > cur[2]
}

// IsStable reports whether v is a plain release version ("vX.Y.Z" or
// "X.Y.Z"). Canary builds carry a pre-release suffix (goreleaser snapshots
// are "vX.Y.Z-SNAPSHOT-<sha>", built from main after the last release) and
// local builds are "dev"; neither is stable.
func IsStable(v string) bool {
	return parseSemver(v) != nil && !strings.Contains(v, "-")
}

// LatestRelease returns the tag of the latest stable release (GitHub's
// "latest" release, which never points at the canary pre-release). Unlike
// CheckCached it neither reads nor writes the home-directory cache and
// works in CI; the caller bounds it with ctx.
func LatestRelease(ctx context.Context) (string, error) {
	rel, err := fetchRelease(ctx, "latest")
	if err != nil {
		return "", err
	}
	return rel.TagName, nil
}

func parseSemver(v string) []int {
	v = strings.TrimPrefix(v, "v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) != 3 {
		return nil
	}
	nums := make([]int, 3)
	for i, p := range parts {
		if idx := strings.IndexByte(p, '-'); idx >= 0 {
			p = p[:idx]
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return nil
			}
			n = n*10 + int(c-'0')
		}
		nums[i] = n
	}
	return nums
}

func cacheDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codecanary"), nil
}

func readCache() (*versionCache, error) {
	dir, err := cacheDir()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, cacheFile))
	if err != nil {
		return nil, err
	}
	var cache versionCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}
	return &cache, nil
}

func writeCache(cache versionCache) error {
	dir, err := cacheDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, cacheFile), data, 0o644)
}

// CheckCached returns the latest version using a 24h cache.
// On cache hit, returns immediately. On cache miss, starts a best-effort
// background refresh (result available next run) and returns the stale
// value if any. The goroutine is fire-and-forget — it self-terminates
// via checkTimeout and the cache write is best-effort.
//
// The attempt is recorded before the refresh starts, and another starts
// only retryAfter later: the command often exits before the refresh lands,
// and a refused one (an exhausted rate limit) writes nothing, so without
// the record every command would send another request.
func CheckCached(currentVersion string) (latest string, hasUpdate bool) {
	if currentVersion == "dev" || currentVersion == "" {
		return "", false
	}

	cache, err := readCache()
	if err == nil && time.Since(cache.CheckedAt) < cacheTTL {
		return cache.LatestVersion, IsNewer(currentVersion, cache.LatestVersion)
	}

	// Cache stale or missing — best-effort background refresh.
	if cache == nil || time.Since(cache.AttemptedAt) >= retryAfter {
		attempt := versionCache{AttemptedAt: time.Now()}
		if cache != nil {
			attempt.LatestVersion, attempt.CheckedAt = cache.LatestVersion, cache.CheckedAt
		}
		_ = writeCache(attempt)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
			defer cancel()
			if rel, err := fetchRelease(ctx, "latest"); err == nil {
				_ = writeCache(versionCache{LatestVersion: rel.TagName, CheckedAt: time.Now()})
			}
		}()
	}

	// Return stale cache value if available.
	if cache != nil {
		return cache.LatestVersion, IsNewer(currentVersion, cache.LatestVersion)
	}
	return "", false
}

// Upgrade downloads and installs the specified release (or latest).
// tag should be "" for latest, "canary" for canary, or a specific version tag.
func Upgrade(ctx context.Context, currentVersion, tag string, w io.Writer) error {
	if tag == "" {
		tag = "latest"
	}

	_, _ = fmt.Fprintf(w, "Checking for updates...\n")

	apiCtx, apiCancel := context.WithTimeout(ctx, 30*time.Second)
	defer apiCancel()

	rel, err := fetchRelease(apiCtx, tag)
	if err != nil {
		return fmt.Errorf("fetching release: %w", err)
	}

	if tag == "latest" && currentVersion != "dev" && !IsNewer(currentVersion, rel.TagName) {
		_, _ = fmt.Fprintf(w, "Already up to date (%s).\n", currentVersion)
		return nil
	}

	osName := runtime.GOOS
	arch := runtime.GOARCH
	suffix := fmt.Sprintf("_%s_%s.tar.gz", osName, arch)

	var asset *Asset
	for i := range rel.Assets {
		if strings.HasSuffix(rel.Assets[i].Name, suffix) {
			asset = &rel.Assets[i]
			break
		}
	}
	if asset == nil {
		return fmt.Errorf("no release asset found for %s/%s in %s", osName, arch, rel.TagName)
	}

	// Find checksums asset — required for integrity verification.
	var checksumsAsset *Asset
	for i := range rel.Assets {
		if rel.Assets[i].Name == "checksums.txt" {
			checksumsAsset = &rel.Assets[i]
			break
		}
	}
	if checksumsAsset == nil {
		return fmt.Errorf("release %s is missing checksums.txt — refusing to install unverified binary", rel.TagName)
	}

	_, _ = fmt.Fprintf(w, "Downloading codecanary %s for %s/%s...\n", rel.TagName, osName, arch)

	// Each download gets its own timeout so a slow archive download
	// cannot starve the checksums fetch.
	dlCtx, dlCancel := context.WithTimeout(ctx, upgradeTimeout)
	defer dlCancel()

	archiveData, err := downloadAsset(dlCtx, asset.BrowserDownloadURL)
	if err != nil {
		return fmt.Errorf("downloading archive: %w", err)
	}

	csCtx, csCancel := context.WithTimeout(ctx, 30*time.Second)
	defer csCancel()

	checksumsData, err := downloadAsset(csCtx, checksumsAsset.BrowserDownloadURL)
	if err != nil {
		return fmt.Errorf("downloading checksums: %w", err)
	}
	if err := verifyChecksum(archiveData, asset.Name, checksumsData); err != nil {
		return fmt.Errorf("checksum verification failed: %w", err)
	}

	// Extract binary from tarball.
	binary, err := extractBinary(archiveData)
	if err != nil {
		return fmt.Errorf("extracting binary: %w", err)
	}

	// Replace current binary.
	execPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding current binary: %w", err)
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		return fmt.Errorf("resolving binary path: %w", err)
	}

	if err := replaceBinary(execPath, binary); err != nil {
		return fmt.Errorf("replacing binary: %w", err)
	}

	// macOS: ad-hoc re-sign.
	if runtime.GOOS == "darwin" {
		_ = exec.Command("codesign", "--force", "--sign", "-", execPath).Run()
	}

	// Update cache.
	if tag == "latest" {
		_ = writeCache(versionCache{LatestVersion: rel.TagName, CheckedAt: time.Now()})
	}

	_, _ = fmt.Fprintf(w, "Upgraded to codecanary %s.\n", rel.TagName)
	return nil
}

// downloadAsset fetches a release asset. It never sends a token: asset URLs
// point at github.com, which redirects to a storage host.
func downloadAsset(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes))
}

func verifyChecksum(archiveData []byte, assetName string, checksumsData []byte) error {
	hash := sha256.Sum256(archiveData)
	got := hex.EncodeToString(hash[:])

	for _, line := range strings.Split(string(checksumsData), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == assetName {
			if fields[0] == got {
				return nil
			}
			return fmt.Errorf("expected %s, got %s", fields[0], got)
		}
	}
	return fmt.Errorf("asset %s not found in checksums", assetName)
}

func extractBinary(archiveData []byte) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(archiveData))
	if err != nil {
		return nil, fmt.Errorf("opening gzip: %w", err)
	}
	defer func() { _ = gr.Close() }()

	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// Validate the entry name: must be a clean relative path with no traversal.
		clean := filepath.Clean(hdr.Name)
		if strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") {
			continue
		}
		if filepath.Base(clean) == "codecanary" {
			return io.ReadAll(io.LimitReader(tr, maxDownloadBytes))
		}
	}
	return nil, fmt.Errorf("codecanary binary not found in archive")
}

func replaceBinary(path string, newBinary []byte) error {
	dir := filepath.Dir(path)

	// Write to temp file in the same directory for atomic rename.
	tmp, err := os.CreateTemp(dir, "codecanary-upgrade-*")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()

	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if _, err := tmp.Write(newBinary); err != nil {
		cleanup()
		return fmt.Errorf("writing temp file: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		cleanup()
		return fmt.Errorf("setting permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	// Atomic rename.
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replacing binary: %w", err)
	}
	return nil
}
