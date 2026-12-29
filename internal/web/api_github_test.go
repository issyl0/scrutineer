package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"scrutineer/internal/db"
)

func fakeGitHub(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	prev := githubAPI
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = prev })
	t.Setenv("GITHUB_TOKEN", "")
}

func seedGitHubScan(t *testing.T, s *Server, repoURL string) (db.Repository, db.Scan) {
	t.Helper()
	repo, scan := seedRunningScan(t, s)
	s.DB.Model(&repo).Update("url", repoURL)
	return repo, scan
}

func TestAPISearchGitHubIssuesScopesToTheRepositoryAndRecordsItems(t *testing.T) {
	s, done := newTestServer(t)
	defer done()
	var gotQuery string
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/issues" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.Query().Get("q")
		fmt.Fprint(w, `{"items":[
			{"number":7,"title":"Fix decode overflow","state":"closed","html_url":"https://github.com/example/parser/pull/7","body":"secret body","pull_request":{}},
			{"number":9,"title":"Crash in decode","state":"open","html_url":"https://github.com/example/parser/issues/9","body":"b"}]}`)
	})
	repo, scan := seedGitHubScan(t, s, "https://github.com/example/parser.git")

	w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues?q=%s", repo.ID, url.QueryEscape("decode overflow")), scan.APIToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("search: %d %s", w.Code, w.Body)
	}
	if gotQuery != "decode overflow repo:example/parser" {
		t.Errorf("GitHub query = %q", gotQuery)
	}
	var items []githubIssueResponse
	if err := json.NewDecoder(w.Body).Decode(&items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || !items[0].PullRequest || items[1].PullRequest || items[0].Body != "" {
		t.Fatalf("items = %+v", items)
	}
	var rows []db.ScanGitHubItem
	s.DB.Where("scan_id = ?", scan.ID).Order("number").Find(&rows)
	if len(rows) != 2 || rows[0].Number != 7 || rows[0].Title != "Fix decode overflow" || !rows[0].PullRequest {
		t.Fatalf("recorded rows = %+v", rows)
	}

	if w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues?q=%s", repo.ID, url.QueryEscape(strings.Repeat("é", 129))), scan.APIToken, ""); w.Code != http.StatusOK {
		t.Errorf("129-character query: %d, want 200", w.Code)
	}

	// A repeat search keeps one row per item.
	apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues?q=decode", repo.ID), scan.APIToken, "")
	var count int64
	s.DB.Model(&db.ScanGitHubItem{}).Where("scan_id = ?", scan.ID).Count(&count)
	if count != 2 {
		t.Errorf("rows after repeat search = %d, want 2", count)
	}
}

func TestAPISearchGitHubIssuesRefusesWideningQualifiers(t *testing.T) {
	s, done := newTestServer(t)
	defer done()
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("GitHub called for a refused query: %s", r.URL)
	})
	repo, scan := seedGitHubScan(t, s, "https://github.com/example/parser")
	for _, q := range []string{"", "decode repo:other/private", "decode ORG:other", "(user:someone)", "-owner:x", strings.Repeat("a", 257)} {
		w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues?q=%s", repo.ID, url.QueryEscape(q)), scan.APIToken, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("q=%q: %d, want 400", q, w.Code)
		}
	}
}

func TestAPIGitHubIssuesNeedAGitHubRepositoryTheScanOwns(t *testing.T) {
	s, done := newTestServer(t)
	defer done()
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("GitHub called: %s", r.URL)
	})
	repo, scan := seedRunningScan(t, s)
	if w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues?q=x", repo.ID), scan.APIToken, ""); w.Code != http.StatusNotFound {
		t.Errorf("non-GitHub repository: %d, want 404", w.Code)
	}
	other := db.Repository{URL: "https://github.com/example/other", Name: "other"}
	s.DB.Create(&other)
	if w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues/1", other.ID), scan.APIToken, ""); w.Code != http.StatusForbidden {
		t.Errorf("another repository: %d, want 403", w.Code)
	}
}

func TestAPIGetGitHubIssue(t *testing.T) {
	s, done := newTestServer(t)
	defer done()
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/parser/issues/9":
			fmt.Fprint(w, `{"number":9,"title":"Crash in decode","state":"open","html_url":"https://github.com/example/parser/issues/9","body":"`+strings.Repeat("x", githubIssueBodyMax+10)+`"}`)
		case "/repos/example/parser/issues/10":
			fmt.Fprint(w, `{"number":10,"title":"Elsewhere","state":"open","html_url":"https://evil.example/10","body":""}`)
		default:
			http.NotFound(w, r)
		}
	})
	repo, scan := seedGitHubScan(t, s, "https://github.com/example/parser")
	w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues/9", repo.ID), scan.APIToken, "")
	var item githubIssueResponse
	if err := json.NewDecoder(w.Body).Decode(&item); err != nil || w.Code != http.StatusOK {
		t.Fatalf("get: %d %v", w.Code, err)
	}
	if item.Number != 9 || !strings.HasSuffix(item.Body, "... truncated ...") || len(item.Body) > githubIssueBodyMax+20 {
		t.Errorf("item = %d, body length %d", item.Number, len(item.Body))
	}
	if w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues/404", repo.ID), scan.APIToken, ""); w.Code != http.StatusNotFound {
		t.Errorf("missing issue: %d, want 404", w.Code)
	}
	if w := apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues/0", repo.ID), scan.APIToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("bad number: %d, want 400", w.Code)
	}
	apiReq(t, s, "GET", fmt.Sprintf("/api/repositories/%d/github/issues/10", repo.ID), scan.APIToken, "")
	var numbers []int
	s.DB.Model(&db.ScanGitHubItem{}).Where("scan_id = ?", scan.ID).Pluck("number", &numbers)
	if len(numbers) != 1 || numbers[0] != 9 {
		t.Errorf("recorded numbers = %v, want [9]: a link off github.com is not recorded", numbers)
	}
}

func TestGitHubRepoSlug(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/example/parser":      "example/parser",
		"https://github.com/example/parser.git":  "example/parser",
		"https://GitHub.com/example/parser/":     "example/parser",
		"https://gitlab.com/example/parser":      "",
		"https://github.com/example":             "",
		"https://github.com/example/parser/tree": "",
		"https://github.com/ex ample/parser":     "",
	} {
		got, ok := githubRepoSlug(in)
		if got != want || ok != (want != "") {
			t.Errorf("githubRepoSlug(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}
