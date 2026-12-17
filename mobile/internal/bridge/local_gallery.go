package bridge

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	mp "media-decision/mobileapi/protocol"
)

// LocalAlbum wraps a device album with its local count and cover metadata.
type LocalAlbum = NativeAlbum

// LocalAlbumsResponse is returned by GET /_mobile/local/albums.
type LocalAlbumsResponse struct {
	Permission PermissionStatus `json:"permission"`
	Albums     []LocalAlbum     `json:"albums"`
	TotalCount int              `json:"total_count"`
}

// LocalAssetItem is one local photo-library item enriched with sync status.
type LocalAssetItem struct {
	NativeAsset
	Synced bool `json:"synced"`
}

// LocalAssetsResponse is returned by GET /_mobile/local/assets.
type LocalAssetsResponse struct {
	Permission PermissionStatus `json:"permission"`
	Items      []LocalAssetItem `json:"items"`
	HasMore    bool             `json:"has_more"`
	Offset     int              `json:"offset"`
	Limit      int              `json:"limit"`
}

// RequestPermission asks the native library for read/write permission and stores
// the most recent status on the bridge.
func (b *Bridge) RequestPermission(ctx context.Context) (PermissionStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	perm, err := b.lib.RequestPermission(ctx)
	b.permMu.Lock()
	b.permAsked = true
	b.lastPerm = perm
	b.permMu.Unlock()
	return perm, err
}

func (b *Bridge) ensureReadPermission(ctx context.Context) (PermissionStatus, error) {
	b.permMu.Lock()
	asked := b.permAsked
	prev := b.lastPerm
	b.permMu.Unlock()
	if asked && prev != "" && prev != PermissionAuthorized && prev != PermissionLimited {
		return prev, nil
	}
	return b.RequestPermission(ctx)
}

// ListLocalAlbums returns all device albums sorted by count descending.
func (b *Bridge) ListLocalAlbums(ctx context.Context) (LocalAlbumsResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	perm, err := b.ensureReadPermission(ctx)
	if err != nil {
		return LocalAlbumsResponse{Permission: perm, Albums: []LocalAlbum{}}, err
	}
	if perm != PermissionAuthorized && perm != PermissionLimited {
		return LocalAlbumsResponse{Permission: perm, Albums: []LocalAlbum{}}, nil
	}

	var albums []LocalAlbum
	if lister, ok := b.lib.(AlbumLister); ok {
		albums, err = lister.ListAlbums(ctx)
		if err != nil {
			return LocalAlbumsResponse{Permission: perm, Albums: []LocalAlbum{}}, err
		}
	} else {
		albums, err = b.listAlbumsViaScan(ctx)
		if err != nil {
			return LocalAlbumsResponse{Permission: perm, Albums: []LocalAlbum{}}, err
		}
	}
	if albums == nil {
		albums = []LocalAlbum{}
	}
	total := 0
	for _, a := range albums {
		total += a.Count
	}
	return LocalAlbumsResponse{
		Permission: perm,
		Albums:     albums,
		TotalCount: total,
	}, nil
}

func (b *Bridge) listAlbumsViaScan(ctx context.Context) ([]LocalAlbum, error) {
	byName := map[string]*LocalAlbum{}
	offset := 0
	for {
		page, err := b.lib.ScanAssets(ctx, ScanRequest{Offset: offset, Limit: syncBatchSize})
		if err != nil {
			return nil, err
		}
		for _, a := range page.Items {
			alb, ok := byName[a.AlbumName]
			if !ok {
				byName[a.AlbumName] = &LocalAlbum{
					Name:           a.AlbumName,
					Count:          1,
					CoverLocalID:   a.LocalID,
					CoverMediaType: a.MediaType,
					LatestTakenAt:  a.TakenAt,
				}
				continue
			}
			alb.Count++
			if a.TakenAt > alb.LatestTakenAt {
				alb.LatestTakenAt = a.TakenAt
				alb.CoverLocalID = a.LocalID
				alb.CoverMediaType = a.MediaType
			}
		}
		if !page.HasMore || len(page.Items) == 0 {
			break
		}
		offset += len(page.Items)
	}
	out := make([]LocalAlbum, 0, len(byName))
	for _, alb := range byName {
		out = append(out, *alb)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].LatestTakenAt != out[j].LatestTakenAt {
			return out[i].LatestTakenAt > out[j].LatestTakenAt
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ListLocalAssets returns a page of local phone assets optionally filtered to one album.
func (b *Bridge) ListLocalAssets(ctx context.Context, album string, allAlbums bool, offset, limit int) (LocalAssetsResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}

	perm, err := b.ensureReadPermission(ctx)
	if err != nil {
		return LocalAssetsResponse{Permission: perm, Items: []LocalAssetItem{}, Offset: offset, Limit: limit}, err
	}
	if perm != PermissionAuthorized && perm != PermissionLimited {
		return LocalAssetsResponse{Permission: perm, Items: []LocalAssetItem{}, Offset: offset, Limit: limit}, nil
	}

	req := ScanRequest{Offset: offset, Limit: limit}
	if !allAlbums {
		req.Albums = []string{album}
	}
	page, err := b.lib.ScanAssets(ctx, req)
	if err != nil {
		return LocalAssetsResponse{Permission: perm, Items: []LocalAssetItem{}, Offset: offset, Limit: limit}, err
	}

	sourceID := b.cfgStore.Get().SourceID
	items := make([]LocalAssetItem, 0, len(page.Items))
	for _, a := range page.Items {
		if !allAlbums && a.AlbumName != album {
			continue
		}
		key := assetKeyOf(a)
		synced := false
		if sourceID != "" {
			synced = b.hasPreview(sourceID, key, fingerprintOf(a))
		}
		items = append(items, LocalAssetItem{
			NativeAsset: a,
			Synced:      synced,
		})
	}
	return LocalAssetsResponse{
		Permission: perm,
		Items:      items,
		HasMore:    page.HasMore,
		Offset:     offset,
		Limit:      limit,
	}, nil
}

// GetLocalThumb generates or returns a cached JPEG thumbnail for a local device asset.
func (b *Bridge) GetLocalThumb(ctx context.Context, localID, mediaType string, maxWidth int) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	localID = strings.TrimSpace(localID)
	if localID == "" {
		return nil, errors.New("missing local asset id")
	}
	if maxWidth <= 0 {
		maxWidth = 256
	}
	if maxWidth < 128 {
		maxWidth = 128
	}
	if maxWidth > 720 {
		maxWidth = 720
	}
	if b.thumbCache == nil {
		b.thumbCache = newLocalThumbCache(160, 8<<20)
	}
	cacheKey := fmt.Sprintf("%s|%d", localID, maxWidth)
	if data, ok := b.thumbCache.get(cacheKey); ok {
		return data, nil
	}

	return b.thumbCache.do(ctx, cacheKey, func(runCtx context.Context) ([]byte, error) {
		mt := strings.TrimSpace(mediaType)
		if mt == "" && strings.HasPrefix(localID, "video:") {
			mt = mp.MediaTypeVideo
		}
		frames, _, err := b.lib.GetFrames(runCtx, FramesRequest{
			LocalID:   localID,
			MediaType: mt,
			MaxWidth:  maxWidth,
			Count:     1,
		})
		if err != nil {
			return nil, err
		}
		if len(frames) == 0 || len(frames[0]) == 0 {
			return nil, errors.New("no thumbnail frame returned")
		}
		return frames[0], nil
	})
}

type thumbInflight struct {
	done chan struct{}
	data []byte
	err  error
}

type thumbLRUEntry struct {
	key  string
	data []byte
}

type localThumbCache struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int
	curBytes int
	ll       *list.List
	entries  map[string]*list.Element
	inflight map[string]*thumbInflight
	sem      chan struct{}
}

func newLocalThumbCache(maxItems, maxBytes int) *localThumbCache {
	return &localThumbCache{
		maxItems: maxItems,
		maxBytes: maxBytes,
		ll:       list.New(),
		entries:  map[string]*list.Element{},
		inflight: map[string]*thumbInflight{},
		sem:      make(chan struct{}, 4),
	}
}

func (c *localThumbCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.ll.MoveToFront(elem)
		ent := elem.Value.(*thumbLRUEntry)
		return append([]byte(nil), ent.data...), true
	}
	return nil, false
}

func (c *localThumbCache) put(key string, data []byte) {
	if len(data) == 0 || len(data) > c.maxBytes {
		return
	}
	cp := append([]byte(nil), data...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		old := elem.Value.(*thumbLRUEntry)
		c.curBytes -= len(old.data)
		old.data = cp
		c.curBytes += len(cp)
		c.ll.MoveToFront(elem)
	} else {
		elem := c.ll.PushFront(&thumbLRUEntry{key: key, data: cp})
		c.entries[key] = elem
		c.curBytes += len(cp)
	}
	for (len(c.entries) > c.maxItems || c.curBytes > c.maxBytes) && c.ll.Len() > 0 {
		back := c.ll.Back()
		if back == nil {
			break
		}
		ent := c.ll.Remove(back).(*thumbLRUEntry)
		delete(c.entries, ent.key)
		c.curBytes -= len(ent.data)
	}
}

func (c *localThumbCache) invalidateLocalIDs(localIDs []string) {
	if len(localIDs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range localIDs {
		prefix := id + "|"
		for k, elem := range c.entries {
			if strings.HasPrefix(k, prefix) {
				ent := c.ll.Remove(elem).(*thumbLRUEntry)
				c.curBytes -= len(ent.data)
				delete(c.entries, k)
			}
		}
	}
}

func (c *localThumbCache) do(ctx context.Context, key string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.ll.MoveToFront(elem)
		data := append([]byte(nil), elem.Value.(*thumbLRUEntry).data...)
		c.mu.Unlock()
		return data, nil
	}
	if in, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-in.done:
			if in.err != nil {
				return nil, in.err
			}
			return append([]byte(nil), in.data...), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	in := &thumbInflight{done: make(chan struct{})}
	c.inflight[key] = in
	c.mu.Unlock()

	select {
	case c.sem <- struct{}{}:
		data, err := fn(ctx)
		<-c.sem
		in.data = data
		in.err = err
	case <-ctx.Done():
		in.err = ctx.Err()
	}

	if in.err == nil && len(in.data) > 0 {
		c.put(key, in.data)
	}

	c.mu.Lock()
	delete(c.inflight, key)
	close(in.done)
	c.mu.Unlock()

	if in.err != nil {
		return nil, in.err
	}
	return append([]byte(nil), in.data...), nil
}
