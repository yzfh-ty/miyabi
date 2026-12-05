package javdb

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/magnet"
	"golang.org/x/net/html"
)

// Magnets fetches the magnet list for a JavDB movie id. Callers treat any error
// as "no magnets from JavDB" and continue with the other sources.
func (c *Client) Magnets(ctx context.Context, movieID string) ([]domain.Magnet, error) {
	movieID = strings.TrimSpace(movieID)
	if movieID == "" {
		return nil, errors.New("JavDB movie ID is required")
	}
	// Keep authenticated App results where available. Anonymous clients use the detail page.
	token, _ := c.categorySession.Load().(string)
	var apiErr error
	if token != "" {
		var data wireMagnetsData
		apiErr = c.accountJSON(ctx, "/api/v4/movies/"+url.PathEscape(movieID)+"/magnets", nil, &data, token)
		if apiErr == nil && len(data.Magnets) > 0 {
			return magnetsFromWire(data.Magnets), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	body, err := c.fetchWebHTML(ctx, "/v/"+url.PathEscape(movieID), nil)
	if err != nil {
		return nil, errors.Join(err, apiErr)
	}
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	details := htmlFind(document, func(n *html.Node) bool { return htmlIsElement(n, "h2") && htmlHasClass(n, "title") })
	if details == nil {
		return nil, errors.New("JavDB 网页缺少影片详情")
	}
	return webMagnets(document), nil
}

func magnetsFromWire(items []wireMagnet) []domain.Magnet {
	magnets := make([]domain.Magnet, 0, len(items))
	for _, item := range items {
		hash := strings.ToLower(strings.TrimSpace(item.Hash))
		if hash == "" {
			continue
		}
		magnets = append(magnets, domain.Magnet{
			Hash:        hash,
			Name:        item.Name,
			Size:        item.SizeMiB << 20,
			HasSubtitle: item.CNSub,
			HD:          item.HD,
			FilesCount:  item.FilesCount,
			CreatedAt:   item.CreatedAt,
			Sources:     []string{domain.MagnetSourceJavDB},
		})
	}
	return magnets
}

// MagnetSource adapts the client to magnet.Source. It only queries when the
// caller supplies a JavDB id; otherwise it is skipped so the aggregator ignores
// it without counting a failure.
type MagnetSource struct{ client *Client }

func NewMagnetSource(client *Client) *MagnetSource { return &MagnetSource{client: client} }

func (*MagnetSource) Name() string { return domain.MagnetSourceJavDB }

func (s *MagnetSource) Find(ctx context.Context, ref domain.MovieRef) ([]domain.Magnet, error) {
	if strings.TrimSpace(ref.JavdbID) == "" {
		return nil, magnet.ErrSkipped
	}
	return s.client.Magnets(ctx, ref.JavdbID)
}

var webMagnetHashPattern = regexp.MustCompile(`(?i)urn:btih:([0-9a-f]{40})`)

// webMagnets reads the magnet panel of a public movie page. The panel is the
// only remaining source: JavDB retired the anonymous magnets API.
func webMagnets(document *html.Node) []domain.Magnet {
	container := htmlFind(document, func(n *html.Node) bool {
		return htmlIsElement(n, "div") && htmlHasClass(n, "magnet-links")
	})
	if container == nil {
		return []domain.Magnet{}
	}
	magnets := make([]domain.Magnet, 0)
	for _, item := range htmlFindAll(container, func(n *html.Node) bool {
		return htmlIsElement(n, "div") && htmlHasClass(n, "item")
	}) {
		link := htmlFind(item, func(n *html.Node) bool {
			return htmlIsElement(n, "a") && strings.HasPrefix(htmlAttr(n, "href"), "magnet:")
		})
		if link == nil {
			continue
		}
		hash := webMagnetHash(htmlAttr(link, "href"))
		if hash == "" {
			continue
		}
		name := ""
		if node := htmlFind(link, func(n *html.Node) bool {
			return htmlIsElement(n, "span") && htmlHasClass(n, "name")
		}); node != nil {
			name = strings.TrimSpace(htmlText(node))
		}
		filesCount, _ := strconv.Atoi(htmlAttr(item, "data-files"))
		magnet := domain.Magnet{
			Hash:       hash,
			Name:       name,
			FilesCount: filesCount,
			CreatedAt:  webMagnetDate(htmlAttr(item, "data-date")),
			Sources:    []string{domain.MagnetSourceJavDB},
		}
		if size, err := strconv.ParseInt(strings.TrimSpace(htmlAttr(item, "data-size")), 10, 64); err == nil && size > 0 {
			magnet.Size = size << 20
		}
		for _, tag := range htmlFindAll(link, func(n *html.Node) bool {
			return htmlIsElement(n, "span") && htmlHasClass(n, "tag")
		}) {
			text := strings.TrimSpace(htmlText(tag))
			if text == "" {
				continue
			}
			duplicate := false
			for _, existing := range magnet.Tags {
				if existing == text {
					duplicate = true
					break
				}
			}
			if !duplicate {
				magnet.Tags = append(magnet.Tags, text)
			}
			switch {
			case strings.Contains(text, domain.MagnetTagSubtitle):
				magnet.HasSubtitle = true
			case text == domain.MagnetTagHD:
				magnet.HD = true
			}
		}
		magnets = append(magnets, magnet)
	}
	return magnets
}

func webMagnetHash(href string) string {
	match := webMagnetHashPattern.FindStringSubmatch(href)
	if len(match) != 2 {
		return ""
	}
	return strings.ToLower(match[1])
}

func webMagnetDate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) != 8 {
		return ""
	}
	if _, err := strconv.Atoi(value); err != nil {
		return ""
	}
	return value[:4] + "-" + value[4:6] + "-" + value[6:]
}
