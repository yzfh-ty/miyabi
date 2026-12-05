package javdb

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/magnet"
)

// Magnets returns the magnets embedded in the public movie detail page.
// JavDB no longer serves the anonymous /api/v4/movies/{id}/magnets endpoint;
// its detail page remains the only anonymous source of magnet links.
func (c *Client) Magnets(ctx context.Context, movieID string) ([]domain.Magnet, error) {
	movieID = strings.TrimSpace(movieID)
	if movieID == "" {
		return nil, errors.New("JavDB movie ID is required")
	}
	if token, _ := c.categorySession.Load().(string); token != "" {
		var data wireMagnetsData
		if err := c.accountJSON(ctx, "/api/v4/movies/"+url.PathEscape(movieID)+"/magnets", nil, &data, token); err == nil && len(data.Magnets) > 0 {
			return magnetsFromWire(data.Magnets), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	detail, err := c.movieDetailFromWeb(ctx, movieID, true)
	if err != nil {
		return nil, err
	}
	return detail.Magnets, nil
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
