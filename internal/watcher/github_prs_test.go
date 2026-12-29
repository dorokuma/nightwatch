package watcher_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/watcher"
)

type memCursors struct {
	mu sync.Mutex
	m  map[string]string
}

func (c *memCursors) GetWatcherCursor(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *memCursors) SetWatcherCursor(key, value string, _ int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]string)
	}
	c.m[key] = value
	return nil
}

type recordingPRCallbacks struct {
	mu     sync.Mutex
	opened []watcher.DiscoveredPR
	closed []int
}

func (r *recordingPRCallbacks) OnPRDiscovered(_ context.Context, pr watcher.DiscoveredPR) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opened = append(r.opened, pr)
}
func (r *recordingPRCallbacks) OnPRClosedUpstream(_ context.Context, _ string, prNumber int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, prNumber)
}

func prJSON(num int, title, assoc, headFullName string, draft bool, labels []string, sha string) string {
	labJSON := make([]string, 0, len(labels))
	for _, l := range labels {
		labJSON = append(labJSON, `{"name":"`+l+`"}`)
	}
	return fmt.Sprintf(`{"number":%d,"title":%q,"draft":%t,"author_association":%q,"user":{"login":"alice"},`+
		`"base":{"ref":"main","sha":"base-sha","repo":{"full_name":"acme/app"}},`+
		`"head":{"ref":"feat","sha":%q,"repo":{"full_name":%q}},"labels":[%s]}`,
		num, title, draft, assoc, sha, headFullName, strings.Join(labJSON, ","))
}

func TestGitHubPRPoller_ETag304PaginationFiltersExternalAndClosedConfirm(t *testing.T) {
	var (
		mu         sync.Mutex
		requests   int
		etagHeader string
	)
	etag := `"etag-v1"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer read-pat" {
			t.Errorf("expected read-pat Authorization, got %q", r.Header.Get("Authorization"))
		}
		if inm := r.Header.Get("If-None-Match"); inm != "" && r.URL.Query().Get("page") == "" {
			mu.Lock()
			etagHeader = inm
			mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/pulls/9"):
			_, _ = w.Write([]byte(`{"state":"closed"}`))
		case strings.HasSuffix(path, "/pulls/8"):
			_, _ = w.Write([]byte(`{"state":"open"}`))
		case r.URL.Query().Get("page") == "2":
			w.Header().Set("ETag", etag)
			_, _ = w.Write([]byte("[" + prJSON(3, "third", "OWNER", "acme/app", false, []string{"ready"}, "sha-3") + "," +
				prJSON(7, "fork author", "NONE", "acme/app", false, []string{"ready"}, "sha-7") + "]"))
		default:
			w.Header().Set("ETag", etag)
			w.Header().Set("Link", `<http://`+r.Host+`/repos/acme/app/pulls?per_page=50&page=2>; rel="next"`)
			body := "[" +
				prJSON(1, "internal ready", "MEMBER", "acme/app", false, []string{"ready"}, "sha-1") + "," +
				prJSON(2, "draft skip", "OWNER", "acme/app", true, []string{"ready"}, "sha-2") + "," +
				prJSON(4, "wrong label", "OWNER", "acme/app", false, []string{"other"}, "sha-4") + "," +
				prJSON(5, "external fork", "CONTRIBUTOR", "evil-fork/app", false, []string{"ready"}, "sha-5") + "," +
				prJSON(6, "outside assoc", "NONE", "acme/app", false, []string{"ready"}, "sha-6") +
				"]"
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()

	cursors := &memCursors{}
	cb := &recordingPRCallbacks{}
	w := &watcher.GitHubPRPoller{
		RepoID:    "repo-1",
		RepoSlug:  "acme/app",
		APIURL:    srv.URL,
		Token:     "read-pat",
		Labels:    []string{"ready"},
		Client:    srv.Client(),
		Cursors:   cursors,
		Callbacks: cb,
		ListOpen:  func(string) ([]int, error) { return []int{1, 3, 8, 9}, nil },
	}
	emitted, err := w.PollOnce(context.Background())
	if err != nil || emitted != 5 {
		t.Fatalf("expected 5 discovered PRs, got %d err=%v", emitted, err)
	}
	if len(cb.opened) != 5 || len(cb.closed) != 1 || cb.closed[0] != 9 {
		t.Fatalf("unexpected callbacks: opened=%d closed=%v", len(cb.opened), cb.closed)
	}
	byNum := make(map[int]watcher.DiscoveredPR)
	for _, pr := range cb.opened {
		byNum[pr.PRNumber] = pr
	}
	if byNum[1].IsExternal || byNum[1].HeadSHA != "sha-1" {
		t.Fatalf("internal PR misclassified: %+v", byNum[1])
	}
	if !byNum[5].IsExternal || !byNum[6].IsExternal {
		t.Fatalf("external PRs must be flagged: 5=%+v 6=%+v", byNum[5], byNum[6])
	}
	if v, ok := cursors.GetWatcherCursor("watcher:github_prs:etag:repo-1"); !ok || v != etag {
		t.Fatalf("ETag cursor not persisted: %q ok=%v", v, ok)
	}
	// Second poll sends If-None-Match and short-circuits on 304 with ZERO callbacks.
	before := requests
	emitted, err = w.PollOnce(context.Background())
	if err != nil || emitted != 0 || requests != before+1 || etagHeader != etag {
		t.Fatalf("expected 304 zero-cost short-circuit: emitted=%d requests=%d inm=%q err=%v", emitted, requests, etagHeader, err)
	}
	if len(cb.opened) != 5 || len(cb.closed) != 1 {
		t.Fatal("304 poll must not emit any discovery or close callback")
	}
}

func TestGitHubPRPoller_FiftyPlusPRsAcrossPagesETagIsolationAndCrossHostLinkRejected(t *testing.T) {
	var (
		mu        sync.Mutex
		inmByPage = map[string]string{}
	)
	etagP1 := `"etag-page-1"`
	etagP2 := `"etag-page-2"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		if !strings.Contains(r.URL.Path, "/pulls/") {
			mu.Lock()
			inmByPage[page] = r.Header.Get("If-None-Match")
			mu.Unlock()
		}
		if r.Header.Get("Authorization") != "Bearer read-pat" {
			t.Errorf("expected Bearer read-pat, got %q", r.Header.Get("Authorization"))
		}
		if strings.Contains(r.URL.Path, "/pulls/") {
			switch {
			case strings.HasSuffix(r.URL.Path, "/pulls/1"):
				_, _ = w.Write([]byte(`{"state":"open"}`))
			case strings.HasSuffix(r.URL.Path, "/pulls/999"):
				w.WriteHeader(http.StatusNotFound)
			default:
				t.Errorf("unexpected confirm path %q", r.URL.Path)
			}
			return
		}
		switch page {
		case "1":
			w.Header().Set("ETag", etagP1)
			w.Header().Set("Link", `<http://`+r.Host+`/repos/acme/app/pulls?per_page=50&page=2>; rel="next"`)
			items := make([]string, 0, 50)
			for i := 1; i <= 50; i++ {
				items = append(items, prJSON(i, "pr", "OWNER", "acme/app", false, []string{"ready"}, "sha"))
			}
			_, _ = w.Write([]byte("[" + strings.Join(items, ",") + "]"))
		case "2":
			w.Header().Set("ETag", etagP2)
			items := make([]string, 0, 5)
			for i := 51; i <= 55; i++ {
				items = append(items, prJSON(i, "pr", "OWNER", "acme/app", false, []string{"ready"}, "sha"))
			}
			_, _ = w.Write([]byte("[" + strings.Join(items, ",") + "]"))
		default:
			t.Errorf("unexpected page %q path %q", page, r.URL.Path)
		}
	}))
	defer srv.Close()

	cursors := &memCursors{}
	cb := &recordingPRCallbacks{}
	w := &watcher.GitHubPRPoller{
		RepoID: "repo-many", RepoSlug: "acme/app", APIURL: srv.URL, Token: "read-pat",
		Client: srv.Client(), Cursors: cursors, Callbacks: cb,
		ListOpen: func(string) ([]int, error) { return []int{1, 999}, nil },
	}
	// Seed the page-1 ETag cursor: page 2 must NOT receive it, and page 2's ETag must NOT overwrite it.
	_ = cursors.SetWatcherCursor("watcher:github_prs:etag:repo-many", etagP1, 0)
	emitted, err := w.PollOnce(context.Background())
	if err != nil || emitted != 55 {
		t.Fatalf("expected all 55 PRs across 2 pages, got emitted=%d err=%v", emitted, err)
	}
	if len(cb.opened) != 55 || len(cb.closed) != 1 || cb.closed[0] != 999 {
		t.Fatalf("50+ PRs must emit discoveries and confirm upstream closures: opened=%d closed=%v", len(cb.opened), cb.closed)
	}
	mu.Lock()
	defer mu.Unlock()
	if inmByPage["1"] != etagP1 || inmByPage["2"] != "" {
		t.Fatalf("cross-page If-None-Match pollution: page1=%q page2=%q", inmByPage["1"], inmByPage["2"])
	}
	if v, _ := cursors.GetWatcherCursor("watcher:github_prs:etag:repo-many"); v != etagP1 {
		t.Fatalf("page-2 ETag overwrote page-1 cursor: %q", v)
	}
}

func TestGitHubPRPoller_RejectsCrossHostNextLink(t *testing.T) {
	var visited []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visited = append(visited, r.URL.Path)
		w.Header().Set("Link", `<https://evil.example/repos/acme/app/pulls?per_page=50&page=2>; rel="next"`)
		_, _ = w.Write([]byte("[" + prJSON(1, "pr", "OWNER", "acme/app", false, nil, "sha") + "]"))
	}))
	defer srv.Close()
	cb := &recordingPRCallbacks{}
	w := &watcher.GitHubPRPoller{
		RepoID: "repo-xhost", RepoSlug: "acme/app", APIURL: srv.URL, Token: "read-pat",
		Client: srv.Client(), Callbacks: cb,
	}
	emitted, err := w.PollOnce(context.Background())
	if err != nil || emitted != 1 || len(visited) != 1 {
		t.Fatalf("cross-host Link must be refused: emitted=%d requests=%v err=%v", emitted, visited, err)
	}
}

func TestBuildPRPollers_ReadTokenSelectedFromConfig(t *testing.T) {
	t.Setenv("NW_PR_READ", "repo-read-pat")
	t.Setenv("NW_GLOBAL_READ", "global-read-pat")
	cfg := config.Default(t.TempDir())
	cfg.Credentials.GitHubReadTokenEnv = "NW_GLOBAL_READ"
	cfg.Repos = []config.RepoTargetConfig{{
		RepoConfig: config.RepoConfig{Name: "alpha", Path: t.TempDir(), RemoteRepo: "acme/alpha"},
		PRPoll:     config.PRPollConfig{Enabled: true, IntervalSec: 60, APIBaseURL: "https://api.github.com", TokenEnv: "NW_PR_READ"},
	}}
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	pollers := watcher.BuildPRPollers(cfg, &memCursors{}, &recordingPRCallbacks{}, nil)
	if len(pollers) != 1 || pollers[0].Name() != "github_prs" || pollers[0].Interval() != 60*time.Second {
		t.Fatalf("unexpected pollers: %+v", pollers)
	}
	p := pollers[0].(*watcher.GitHubPRPoller)
	if p.Token != "repo-read-pat" || p.RepoSlug != "acme/alpha" {
		t.Fatalf("expected per-repo read token and normalized slug, got %+v", p)
	}
	if got := watcher.EnabledPRPollerRepos(cfg); len(got) != 1 || got[0] != p.RepoID {
		t.Fatalf("EnabledPRPollerRepos mismatch: %v (want %s)", got, p.RepoID)
	}
	cfg.Repos[0].PRPoll.Enabled = false
	if got := watcher.EnabledPRPollerRepos(cfg); len(got) != 0 {
		t.Fatalf("disabled pr_poll must yield no repos, got %v", got)
	}
}
