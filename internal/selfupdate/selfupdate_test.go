package selfupdate

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestIsNewer(t *testing.T) {
	tests := []struct {
		current, latest string
		want            bool
	}{
		{"v0.1.0", "v0.2.0", true},
		{"v0.2.0", "v0.1.0", false},
		{"v0.1.0", "v0.1.0", false},
		{"v1.0.0", "v0.9.9", false},
		{"v0.9.9", "v1.0.0", true},
		{"v0.1.0", "v0.1.1", true},
		{"v0.1.1", "v0.1.0", false},
		{"0.1.0", "0.2.0", true},        // without v prefix
		{"v0.1.0", "0.2.0", true},       // mixed prefix
		{"dev", "v0.1.0", false},        // dev version
		{"v1.0.0-rc1", "v1.0.0", false}, // pre-release same version
		{"v0.9.0", "v1.0.0-rc1", true},  // pre-release newer major
		{"", "v1.0.0", false},
		{"v1.0.0", "", false},
		{"invalid", "v1.0.0", false},
	}

	for _, tt := range tests {
		t.Run(tt.current+"_vs_"+tt.latest, func(t *testing.T) {
			if got := IsNewer(tt.current, tt.latest); got != tt.want {
				t.Errorf("IsNewer(%q, %q) = %v, want %v", tt.current, tt.latest, got, tt.want)
			}
		})
	}
}

func TestParseSemver(t *testing.T) {
	tests := []struct {
		input string
		want  []int
	}{
		{"v1.2.3", []int{1, 2, 3}},
		{"1.2.3", []int{1, 2, 3}},
		{"v0.0.0", []int{0, 0, 0}},
		{"v1.2.3-rc1", []int{1, 2, 3}},
		{"dev", nil},
		{"", nil},
		{"v1.2", nil},
		{"v1.2.abc", nil},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := parseSemver(tt.input)
			if tt.want == nil {
				if got != nil {
					t.Errorf("parseSemver(%q) = %v, want nil", tt.input, got)
				}
				return
			}
			if got == nil {
				t.Errorf("parseSemver(%q) = nil, want %v", tt.input, tt.want)
				return
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("parseSemver(%q)[%d] = %d, want %d", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestIsStable(t *testing.T) {
	tests := []struct {
		v    string
		want bool
	}{
		{"v0.6.24", true},
		{"0.6.24", true},
		{"v0.6.24-SNAPSHOT-d0d9bc4", false}, // canary build
		{"dev", false},
		{"", false},
		{"v1.2", false},
	}
	for _, tt := range tests {
		if got := IsStable(tt.v); got != tt.want {
			t.Errorf("IsStable(%q) = %v, want %v", tt.v, got, tt.want)
		}
	}
}

// apiServer stands in for the GitHub API: it answers the latest-release
// request with handler and records the Authorization header of each call.
func apiServer(t *testing.T, handler http.HandlerFunc) (auth *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	old := apiBase
	apiBase = srv.URL
	t.Cleanup(func() { apiBase = old })
	return &seen
}

func setTokens(t *testing.T, codecanary, github, gh string) {
	t.Helper()
	t.Setenv("CODECANARY_GITHUB_TOKEN", codecanary)
	t.Setenv("GITHUB_TOKEN", github)
	t.Setenv("GH_TOKEN", gh)
}

func release(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
}

// The token is read in install.sh's order and sent as a bearer to the API.
func TestFetchRelease_SendsToken(t *testing.T) {
	cases := []struct {
		name, codecanary, github, gh, want string
	}{
		{"none", "", "", "", ""},
		{"GH_TOKEN", "", "", "gh-tok", "Bearer gh-tok"},
		{"GITHUB_TOKEN before GH_TOKEN", "", "github-tok", "gh-tok", "Bearer github-tok"},
		{"CODECANARY_GITHUB_TOKEN first", "cc-tok", "github-tok", "gh-tok", "Bearer cc-tok"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setTokens(t, c.codecanary, c.github, c.gh)
			auth := apiServer(t, release)
			if _, err := LatestRelease(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(*auth) != 1 || (*auth)[0] != c.want {
				t.Errorf("Authorization = %q, want %q", *auth, c.want)
			}
		})
	}
}

// A redirect to another host (here another port) loses the token.
func TestFetchRelease_TokenNotForwardedOnRedirect(t *testing.T) {
	setTokens(t, "", "", "gh-tok")
	var other []string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other = append(other, r.Header.Get("Authorization"))
		release(w, r)
	}))
	defer elsewhere.Close()
	auth := apiServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/release", http.StatusFound)
	})
	tag, err := LatestRelease(context.Background())
	if err != nil || tag != "v9.9.9" {
		t.Fatalf("tag %q, err %v", tag, err)
	}
	if len(*auth) != 1 || (*auth)[0] != "Bearer gh-tok" {
		t.Errorf("API got Authorization %q", *auth)
	}
	if len(other) != 1 || other[0] != "" {
		t.Errorf("redirect target got Authorization %q, want none", other)
	}
}

// Release assets are downloaded without the token.
func TestDownloadAsset_NoToken(t *testing.T) {
	setTokens(t, "cc-tok", "github-tok", "gh-tok")
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("asset"))
	}))
	defer srv.Close()
	if _, err := downloadAsset(context.Background(), srv.URL+"/asset"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "" {
		t.Errorf("asset download got Authorization %q", got)
	}
}

// An exhausted rate limit says so, when it resets, and how to avoid it.
func TestUpgrade_RateLimitError(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("test", -3*3600)
	t.Cleanup(func() { time.Local = old })
	reset := time.Date(2026, 12, 19, 23, 14, 0, 0, time.UTC).Unix() // 20:14 at -03:00

	limited := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
			w.WriteHeader(status)
		}
	}
	cases := []struct {
		name    string
		gh      string
		handler http.HandlerFunc
		want    string
	}{
		{"anonymous 403", "", limited(http.StatusForbidden),
			"fetching release: GitHub API rate limit exhausted for anonymous requests from this IP (60 an hour); it resets at 20:14. Setting GH_TOKEN avoids it, for example: GH_TOKEN=$(gh auth token) codecanary upgrade"},
		{"anonymous 429", "", limited(http.StatusTooManyRequests),
			"fetching release: GitHub API rate limit exhausted for anonymous requests from this IP (60 an hour); it resets at 20:14. Setting GH_TOKEN avoids it, for example: GH_TOKEN=$(gh auth token) codecanary upgrade"},
		{"with a token", "gh-tok", limited(http.StatusForbidden),
			"fetching release: GitHub API rate limit exhausted for the token in GH_TOKEN; it resets at 20:14"},
		{"403 without rate-limit headers", "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
			"fetching release: GitHub API returned 403"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setTokens(t, "", "", c.gh)
			apiServer(t, c.handler)
			err := Upgrade(context.Background(), "v0.1.0", "", io.Discard)
			if err == nil || err.Error() != c.want {
				t.Errorf("err = %v\nwant  %s", err, c.want)
			}
		})
	}
}

// A refresh that does not land is not retried by the next command: one
// request per retryAfter, however many commands run.
func TestCheckCached_RecordsAttempt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	setTokens(t, "", "", "")
	var mu sync.Mutex
	calls := 0
	apiServer(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	})
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}

	CheckCached("v0.1.0")
	for deadline := time.Now().Add(5 * time.Second); count() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	for range 3 {
		CheckCached("v0.1.0")
	}
	time.Sleep(200 * time.Millisecond)
	if n := count(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
	cache, err := readCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache.AttemptedAt.IsZero() || !cache.CheckedAt.IsZero() {
		t.Errorf("cache = %+v, want an attempt and no check", cache)
	}

	// Past retryAfter, the next command tries again.
	cache.AttemptedAt = time.Now().Add(-retryAfter - time.Minute)
	if err := writeCache(*cache); err != nil {
		t.Fatal(err)
	}
	CheckCached("v0.1.0")
	for deadline := time.Now().Add(5 * time.Second); count() == 1 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := count(); n != 2 {
		t.Errorf("%d requests after retryAfter, want 2", n)
	}
}
