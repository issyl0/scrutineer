package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"scrutineer/internal/db"
	"scrutineer/internal/httpx"
)

const (
	githubSearchPerPage  = 20
	githubQueryMax       = 256
	githubIssueBodyMax   = 8 << 10
	githubResponseMax    = 4 << 20
	githubRequestTimeout = 30 * time.Second
)

var (
	githubSlugPart = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// A second repo: or org: qualifier widens a GitHub search beyond the scanned repository.
	githubScopeQualifier = regexp.MustCompile(`(?i)(^|[\s(])-?(repo|org|user|owner):`)
	errGitHubNotFound    = errors.New("not found on GitHub")
)

type githubIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	PullRequest *struct{} `json:"pull_request"`
}

type githubIssueResponse struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	State       string `json:"state"`
	PullRequest bool   `json:"pull_request"`
	URL         string `json:"url"`
	Body        string `json:"body,omitempty"`
}

func githubRepoSlug(repoURL string) (string, bool) {
	u, err := url.Parse(repoURL)
	if err != nil || !strings.EqualFold(u.Host, "github.com") {
		return "", false
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) != 2 || !githubSlugPart.MatchString(parts[0]) || !githubSlugPart.MatchString(parts[1]) {
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

func (s *Server) githubScopedRepo(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, ok := s.repoScopedID(w, r)
	if !ok {
		return "", false
	}
	var repo db.Repository
	if err := s.DB.Select("id, url").First(&repo, id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		writeAPIError(w, http.StatusNotFound, "repository not found")
		return "", false
	} else if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "repository lookup failed")
		return "", false
	}
	slug, ok := githubRepoSlug(repo.URL)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "repository is not hosted on github.com")
		return "", false
	}
	return slug, true
}

func (s *Server) apiSearchGitHubIssues(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.githubScopedRepo(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || utf8.RuneCountInString(q) > githubQueryMax || githubScopeQualifier.MatchString(q) {
		writeAPIError(w, http.StatusBadRequest, "q must be 1 to 256 characters without repo:, org:, user: or owner: qualifiers")
		return
	}
	params := url.Values{"q": {q + " repo:" + slug}, "per_page": {strconv.Itoa(githubSearchPerPage)}}
	var result struct {
		Items []githubIssue `json:"items"`
	}
	if err := githubGet(r.Context(), "/search/issues?"+params.Encode(), &result); err != nil {
		writeAPIError(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]githubIssueResponse, 0, len(result.Items))
	for _, item := range result.Items {
		resp, err := s.recordGitHubItem(r, item)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "recording GitHub item failed")
			return
		}
		resp.Body = ""
		out = append(out, resp)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiGetGitHubIssue(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.githubScopedRepo(w, r)
	if !ok {
		return
	}
	number, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || number < 1 {
		writeAPIError(w, http.StatusBadRequest, "number must be a positive integer")
		return
	}
	var item githubIssue
	if err := githubGet(r.Context(), fmt.Sprintf("/repos/%s/issues/%d", slug, number), &item); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errGitHubNotFound) {
			code = http.StatusNotFound
		}
		writeAPIError(w, code, err.Error())
		return
	}
	resp, err := s.recordGitHubItem(r, item)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "recording GitHub item failed")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) recordGitHubItem(r *http.Request, item githubIssue) (githubIssueResponse, error) {
	resp := githubIssueResponse{
		Number: item.Number, Title: item.Title, State: item.State,
		PullRequest: item.PullRequest != nil, URL: item.HTMLURL, Body: truncateRunes(item.Body, githubIssueBodyMax),
	}
	if sc := scanFromRequest(r); sc != nil && item.Number > 0 && strings.HasPrefix(item.HTMLURL, "https://github.com/") {
		row := db.ScanGitHubItem{
			ScanID: sc.ID, Number: item.Number, Title: item.Title, URL: item.HTMLURL,
			State: item.State, PullRequest: item.PullRequest != nil,
		}
		if err := s.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return resp, err
		}
	}
	return resp, nil
}

func githubGet(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, githubRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", orgImportUA)
	req.Header.Set("Accept", "application/vnd.github+json")
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpx.DoRetry(req, httpx.RetryOptions{})
	if err != nil {
		return fmt.Errorf("GitHub request failed: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errGitHubNotFound
	case resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusTooManyRequests:
		return errors.New("GitHub rate limit reached; set GITHUB_TOKEN to raise it")
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("GitHub returned %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, githubResponseMax)).Decode(out)
}

func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n... truncated ..."
}
