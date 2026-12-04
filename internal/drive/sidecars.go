package drive

import (
	"context"

	"github.com/ppxb/miyabi/internal/pan"
)

type batchMetadataClient interface {
	MetadataLinks(context.Context, string, []string) (map[string]string, error)
	ReadMetadataLink(context.Context, string, int64) ([]byte, error)
}

// SidecarReader resolves each bounded batch once. A missing ID uses the ordinary file lookup.
func SidecarReader(ctx context.Context, sess Session, entries []pan.File) (func(pan.File, int64) ([]byte, error), error) {
	fallback := func(item pan.File, limit int64) ([]byte, error) { return sess.Read(ctx, item.PickCode, limit) }
	s, ok := sess.(*accountSession)
	if !ok || len(entries) < 2 {
		return fallback, nil
	}
	client, ok := s.client.(batchMetadataClient)
	if !ok {
		return fallback, nil
	}
	picks := make([]string, 0, len(entries))
	for _, entry := range entries {
		picks = append(picks, entry.PickCode)
	}
	links, err := readAccount(ctx, s, func(cookie string) (map[string]string, error) { return client.MetadataLinks(ctx, cookie, picks) })
	if err != nil {
		return nil, err
	}
	return func(item pan.File, limit int64) ([]byte, error) {
		if address := links[item.ID]; address != "" {
			body, err := client.ReadMetadataLink(ctx, address, limit)
			if err != nil {
				return nil, err
			}
			return body, s.checkSource()
		}
		return fallback(item, limit)
	}, nil
}
