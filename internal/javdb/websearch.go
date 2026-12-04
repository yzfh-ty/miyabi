package javdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/domain"
)

var webSearchBoxRe = regexp.MustCompile(`(?is)<a href="/v/([A-Za-z0-9]+)"[^>]*class="box".*?<div class="video-title"><strong>([^<]*)</strong>`)

type webSearchResult struct {
	id   string
	code string
}

// parseWebSearch extracts (id, code) pairs from an anonymous search page.
func parseWebSearch(body string) []webSearchResult {
	var results []webSearchResult
	seen := make(map[string]bool)
	for _, match := range webSearchBoxRe.FindAllStringSubmatch(body, -1) {
		id, code := strings.TrimSpace(match[1]), strings.TrimSpace(match[2])
		if id == "" || code == "" || seen[id] {
			continue
		}
		seen[id] = true
		results = append(results, webSearchResult{id: id, code: code})
	}
	return results
}

func checkedWebSearch(body string) ([]webSearchResult, error) {
	matches := parseWebSearch(body)
	if len(matches) == 0 && (!strings.Contains(body, `class="movie-list`) || strings.Contains(body, `href="/v/`) || strings.Contains(body, `href='/v/`)) {
		return nil, domain.E(domain.KindUpstream, "JavDB 返回了无法识别的搜索页面", nil)
	}
	return matches, nil
}

// ResolveMovieID resolves a catalogue number to a JavDB movie ID. A signed-in
// account uses the official App API; anonymous requests use the public website.
func (c *Client) ResolveMovieID(ctx context.Context, number string) (string, error) {
	layers := codeid.Layers(number)
	if len(layers) == 0 {
		return "", errors.New("catalogue number is required")
	}

	var results []webSearchResult
	queried := make(map[string]bool)
	for level, candidates := range layers {
		for _, candidate := range candidates {
			for _, query := range codeid.Queries(candidate) {
				if id, err := matchWebResults(results, []string{candidate}, false); err != nil {
					return "", err
				} else if id != "" {
					return id, nil
				}
				if queried[query] {
					continue
				}
				queried[query] = true
				matches, err := c.searchMovieCandidates(ctx, query)
				if err != nil {
					return "", err
				}
				results = append(results, matches...)
			}
		}
		for _, completed := range layers[:level+1] {
			for _, equivalent := range []bool{false, true} {
				id, err := matchWebResults(results, completed, equivalent)
				if err != nil || id != "" {
					return id, err
				}
			}
		}
	}
	return "", domain.E(domain.KindNotFound, "JavDB 未找到对应影片", nil)
}

func (c *Client) searchMovieCandidates(ctx context.Context, query string) ([]webSearchResult, error) {
	var authErr error
	if token, _ := c.categorySession.Load().(string); token != "" {
		var data struct {
			Movies []wireMovieReference `json:"movies"`
		}
		authErr = c.accountJSON(ctx, "/api/v2/search", url.Values{"q": {query}}, &data, token)
		if authErr == nil {
			matches := make([]webSearchResult, 0, len(data.Movies))
			for _, movie := range data.Movies {
				id, code := strings.TrimSpace(movie.ID), strings.TrimSpace(movie.Number)
				if id != "" && code != "" {
					matches = append(matches, webSearchResult{id: id, code: code})
				}
			}
			return matches, nil
		}
		if !requiresWebFallback(authErr) {
			return nil, authErr
		}
	}
	body, err := c.fetchWebHTML(ctx, "/search", url.Values{"q": {query}, "f": {"all"}})
	if err == nil {
		return checkedWebSearch(string(body))
	}
	if authErr != nil && ctx.Err() == nil {
		return nil, authErr
	}
	return nil, err
}

func matchWebResults(results []webSearchResult, candidates []string, equivalent bool) (string, error) {
	ids := make(map[string]struct{})
	matched := ""
	for _, result := range results {
		for _, candidate := range candidates {
			var ok bool
			if equivalent {
				ok = codeid.IsFormatEquivalent(result.code, candidate)
			} else {
				ok = codeid.Normalize(result.code) == candidate
			}
			if ok {
				if _, exists := ids[result.id]; !exists {
					ids[result.id] = struct{}{}
					matched = result.id
				}
			}
		}
	}
	if len(ids) > 1 {
		kind := "exact"
		if equivalent {
			kind = "format-equivalent"
		}
		return "", fmt.Errorf("catalogue number %s has multiple %s JavDB matches", candidates[0], kind)
	}
	return matched, nil
}
