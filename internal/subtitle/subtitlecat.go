package subtitle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/netx"
	"golang.org/x/net/html"
)

const defaultSubtitleCatOrigin = "https://subtitlecat.com"

type SubtitleCatProvider struct {
	origin string
	client *resty.Client
}

func NewSubtitleCatProvider(proxyManager *netx.ProxyManager) *SubtitleCatProvider {
	opts := netx.RestyOptions{Timeout: 15 * time.Second}
	client := netx.NewRestyClient(proxyManager, opts)
	client.SetRetryCount(2).SetRetryWaitTime(time.Second).SetHeader("User-Agent", "Mozilla/5.0")
	return &SubtitleCatProvider{origin: defaultSubtitleCatOrigin, client: client}
}

type catSearchEntry struct {
	Name      string
	DetailURL string
}

func (p *SubtitleCatProvider) Search(ctx context.Context, code string) ([]Candidate, error) {
	clean := strings.TrimSpace(code)
	if clean == "" {
		return nil, nil
	}

	searchURL := fmt.Sprintf("%s/index.php?search=%s", p.origin, url.QueryEscape(clean))
	resp, err := p.client.R().SetContext(ctx).Get(searchURL)
	if err != nil {
		return nil, fmt.Errorf("subtitlecat search request: %w", err)
	}
	if resp.StatusCode() != 200 {
		return nil, fmt.Errorf("subtitlecat search status %d", resp.StatusCode())
	}

	entries := parseSubtitleCatSearch(resp.Body(), p.origin)
	if len(entries) == 0 {
		return nil, nil
	}

	filtered := entries[:0]
	for _, entry := range entries {
		if identifies(entry.Name, code) {
			filtered = append(filtered, entry)
		}
	}
	entries = filtered
	if len(entries) > 5 {
		entries = entries[:5]
	}

	var candidates []Candidate
	var failures []error
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return candidates, ctx.Err()
		default:
		}

		detailResp, err := p.client.R().SetContext(ctx).Get(entry.DetailURL)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if detailResp.StatusCode() != 200 {
			failures = append(failures, fmt.Errorf("subtitle detail HTTP %d", detailResp.StatusCode()))
			continue
		}

		items := parseSubtitleCatDetail(detailResp.Body(), entry.Name, p.origin)
		candidates = append(candidates, items...)
	}

	if len(candidates) == 0 {
		return nil, errors.Join(failures...)
	}
	return candidates, nil
}

func parseSubtitleCatSearch(body []byte, origin string) []catSearchEntry {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}

	var entries []catSearchEntry
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			href := getAttr(n, "href")
			if strings.Contains(href, "subs/") {
				name := extractText(n)
				if name != "" {
					fullURL := href
					if !strings.HasPrefix(href, "http") {
						fullURL = origin + "/" + strings.TrimPrefix(href, "/")
					}
					entries = append(entries, catSearchEntry{
						Name:      name,
						DetailURL: fullURL,
					})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return entries
}

func parseSubtitleCatDetail(body []byte, movieName string, origin string) []Candidate {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}

	var candidates []Candidate
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && hasClass(n, "sub-single") {
			var flagAlt string
			var downloadURL string

			var innerWalk func(*html.Node)
			innerWalk = func(in *html.Node) {
				if in.Type == html.ElementNode {
					if in.Data == "img" && hasClass(in, "flag") {
						flagAlt = getAttr(in, "alt")
					}
					if in.Data == "a" && hasClass(in, "green-link") {
						href := getAttr(in, "href")
						if strings.HasSuffix(strings.ToLower(href), ".srt") {
							if !strings.HasPrefix(href, "http") {
								downloadURL = origin + "/" + strings.TrimPrefix(href, "/")
							} else {
								downloadURL = href
							}
						}
					}
				}
				for c := in.FirstChild; c != nil; c = c.NextSibling {
					innerWalk(c)
				}
			}
			innerWalk(n)

			if downloadURL != "" {
				lang := subtitlemeta.LangUnknown
				switch strings.ToLower(flagAlt) {
				case "zh-cn":
					lang = subtitlemeta.LangSimplifiedChinese
				case "zh-tw":
					lang = subtitlemeta.LangTraditionalChinese
				}

				if lang != subtitlemeta.LangUnknown {
					candidates = append(candidates, Candidate{
						Provider: "SubtitleCat",
						Name:     movieName,
						URL:      downloadURL,
						Format:   "srt",
						Language: lang,
						Version:  subtitlemeta.DetectVersion(movieName),
					})
				}
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	seen := make(map[string]bool)
	for _, candidate := range candidates {
		seen[candidate.URL] = true
	}
	var links func(*html.Node)
	links = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			href := getAttr(n, "href")
			u, err := url.Parse(href)
			if err == nil && strings.HasSuffix(strings.ToLower(u.Path), ".srt") {
				base, _ := url.Parse(origin + "/")
				u = base.ResolveReference(u)
				filename, _ := url.PathUnescape(path.Base(u.Path))
				language := catLanguage(filename)
				if chinese(language) && !seen[u.String()] && (u.Hostname() == "subtitlecat.com" || u.Hostname() == "www.subtitlecat.com") {
					seen[u.String()] = true
					candidates = append(candidates, Candidate{Provider: "SubtitleCat", Name: movieName, URL: u.String(), Format: "srt", Language: language, Version: subtitlemeta.DetectVersion(movieName)})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			links(c)
		}
	}
	links(doc)
	return candidates
}

var catLanguageTag = regexp.MustCompile(`(?i)zh[-_]?(?:cn|tw|hans|hant)`)

func catLanguage(name string) subtitlemeta.Language {
	matches := catLanguageTag.FindAllString(name, -1)
	if len(matches) == 0 {
		return subtitlemeta.LangUnknown
	}
	return subtitlemeta.LanguageHint(matches[len(matches)-1])
}

func getAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, targetClass string) bool {
	classAttr := getAttr(n, "class")
	for _, c := range strings.Fields(classAttr) {
		if c == targetClass {
			return true
		}
	}
	return false
}

func extractText(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			sb.WriteString(node.Data)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(sb.String())
}
