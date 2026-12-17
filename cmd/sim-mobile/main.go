package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type client struct {
	base  string
	token string
	http  *http.Client
}

func (c *client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.base, "/")+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

func (c *client) doExpect(ctx context.Context, method, path string, body any, want ...int) ([]byte, error) {
	code, data, err := c.do(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	ok := false
	for _, w := range want {
		if code == w {
			ok = true
		}
	}
	if !ok {
		return data, fmt.Errorf("%s %s -> HTTP %d: %s", method, path, code, strings.TrimSpace(string(data)))
	}
	return data, nil
}

type syncResponse struct {
	SourceID               string                                `json:"source_id"`
	Generation             int64                                 `json:"generation"`
	Upserted               int                                   `json:"upserted"`
	Missing                int                                   `json:"missing"`
	MissingMarked          int64                                 `json:"missing_marked"`
	Total                  int                                   `json:"total"`
	MissingPreviewAssetIDs []int64                               `json:"missing_preview_asset_ids"`
	Assets                 []protocol.MobileSyncedAsset          `json:"assets"`
	AssetMap               map[string]protocol.MobileSyncedAsset `json:"asset_map"`
}

func main() {
	hub := flag.String("hub", "http://127.0.0.1:8787", "hub URL")
	token := flag.String("token", "", "auth token")
	dir := flag.String("dir", ".", "media directory")
	name := flag.String("name", "Sim Mobile", "device name")
	sinceDays := flag.Int("since-days", 0, "only sync files newer than N days")
	executeDelete := flag.Bool("execute-delete", false, "execute queued delete intents")
	flag.Parse()

	ctx := context.Background()
	c := &client{base: *hub, token: *token, http: &http.Client{Timeout: 120 * time.Second}}

	// 1. Find or create the mobile source.
	body, err := c.doExpect(ctx, http.MethodGet, "/api/v1/sources", nil, 200)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var sources []protocol.Source
	if err := json.Unmarshal(body, &sources); err != nil {
		// Tolerate wrapper shape as well.
		var wrapped struct {
			Sources []protocol.Source `json:"sources"`
		}
		if err2 := json.Unmarshal(body, &wrapped); err2 != nil {
			fmt.Fprintln(os.Stderr, "parse sources:", err)
			os.Exit(1)
		}
		sources = wrapped.Sources
	}
	var source *protocol.Source
	for i := range sources {
		if sources[i].Name == *name && sources[i].Kind == protocol.SourceKindMobile {
			source = &sources[i]
			break
		}
	}
	if source == nil {
		body, err = c.doExpect(ctx, http.MethodPost, "/api/v1/sources", map[string]any{"name": *name, "kind": "mobile"}, 201, 200)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var created protocol.Source
		if err := json.Unmarshal(body, &created); err != nil {
			fmt.Fprintln(os.Stderr, "parse source:", err)
			os.Exit(1)
		}
		source = &created
	}
	fmt.Printf("source: %s (%s, %s)\n", source.Name, source.ID, source.Kind)

	// 2. Scan local directory.
	inputs, err := media.Scan(ctx, *dir, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "scan:", err)
		os.Exit(1)
	}
	if *sinceDays > 0 {
		cutoff := time.Now().Add(-time.Duration(*sinceDays) * 24 * time.Hour).Unix()
		filtered := inputs[:0]
		for _, in := range inputs {
			if in.TakenAt >= cutoff {
				filtered = append(filtered, in)
			}
		}
		inputs = filtered
	}
	fmt.Printf("scanned %d media files in %s\n", len(inputs), *dir)

	// 3. Batch sync metadata.
	const batchSize = 50
	missingPreview := []int64{}
	assetMap := map[string]protocol.MobileSyncedAsset{}
	inputByKey := map[string]protocol.AssetInput{}
	for _, in := range inputs {
		inputByKey[in.AssetKey] = in
	}
	doSync := func(batch []protocol.AssetInput, complete bool) error {
		req := protocol.MobileSyncRequest{Assets: []protocol.MobileAsset{}, Complete: complete, DeviceInfo: map[string]any{"simulated": true, "name": *name}}
		for _, in := range batch {
			req.Assets = append(req.Assets, protocol.MobileAsset{
				AssetKey: in.AssetKey, RelPath: in.RelPath, Filename: in.Filename, Folder: in.Folder,
				MediaType: in.MediaType, Size: in.Size, Mtime: in.Mtime, TakenAt: in.TakenAt,
				Width: in.Width, Height: in.Height, Duration: in.Duration, Fingerprint: in.Fingerprint,
			})
		}
		respBody, err := c.doExpect(ctx, http.MethodPost, "/api/v1/mobile/"+source.ID+"/sync", req, 200)
		if err != nil {
			return err
		}
		var resp syncResponse
		if err := json.Unmarshal(respBody, &resp); err != nil {
			return err
		}
		missingPreview = append(missingPreview, resp.MissingPreviewAssetIDs...)
		for k, v := range resp.AssetMap {
			assetMap[k] = v
		}
		for _, a := range resp.Assets {
			if _, ok := assetMap[a.AssetKey]; !ok {
				assetMap[a.AssetKey] = a
			}
		}
		if complete {
			fmt.Printf("sync complete: upserted=%d missing_marked=%d total=%d missing_preview=%d\n", resp.Upserted, resp.MissingMarked, resp.Total, len(missingPreview))
		}
		return nil
	}
	if len(inputs) == 0 {
		if err := doSync(nil, true); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else {
		for i := 0; i < len(inputs); i += batchSize {
			end := i + batchSize
			if end > len(inputs) {
				end = len(inputs)
			}
			if err := doSync(inputs[i:end], end == len(inputs)); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}

	// 4. Generate and upload previews for assets flagged missing preview.
	if len(missingPreview) > 0 {
		tmpDir, err := os.MkdirTemp("", "sim-mobile-previews-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "temp preview dir:", err)
			os.Exit(1)
		}
		defer os.RemoveAll(tmpDir)
		pv := media.NewPreviewer(tmpDir, 512)
		idToKey := map[int64]string{}
		for k, v := range assetMap {
			idToKey[v.ID] = k
		}
		uploaded := 0
		for _, assetID := range missingPreview {
			key := idToKey[assetID]
			in, ok := inputByKey[key]
			if !ok {
				fmt.Fprintf(os.Stderr, "warning: no local input for asset %d (%s)\n", assetID, key)
				continue
			}
			_, frames, dur, err := pv.Frames(ctx, in.AbsPath, 512, 1)
			if err != nil {
				fmt.Fprintf(os.Stderr, "preview failed for %s: %v\n", in.RelPath, err)
				continue
			}
			url := fmt.Sprintf("/api/v1/mobile/%s/assets/%d/frames", source.ID, assetID)
			if _, err := c.doExpect(ctx, http.MethodPost, url, map[string]any{"frames": frames, "duration": dur}, 200); err != nil {
				fmt.Fprintf(os.Stderr, "upload frames failed for %s: %v\n", in.RelPath, err)
				continue
			}
			uploaded++
		}
		fmt.Printf("uploaded previews: %d/%d\n", uploaded, len(missingPreview))
	}

	// 5. Poll pending delete intents and optionally execute them.
	listBody, err := c.doExpect(ctx, http.MethodGet, "/api/v1/mobile/"+source.ID+"/delete-intents?state=pending", nil, 200)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var intents []protocol.DeleteIntent
	if err := json.Unmarshal(listBody, &intents); err != nil {
		var wrapped struct {
			Intents []protocol.DeleteIntent `json:"intents"`
		}
		if err2 := json.Unmarshal(listBody, &wrapped); err2 != nil {
			fmt.Fprintln(os.Stderr, "parse delete intents:", err)
			os.Exit(1)
		}
		intents = wrapped.Intents
	}
	fmt.Printf("pending delete intents: %d\n", len(intents))
	if *executeDelete && len(intents) > 0 {
		absDir, err := filepath.Abs(*dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		acks := []protocol.DeleteIntentAck{}
		for _, it := range intents {
			rel := it.RelPath
			if strings.TrimSpace(rel) == "" {
				rel = it.AssetKey
			}
			rel = protocol.NormalizeRelPath(rel)
			srcPath := filepath.Join(absDir, filepath.FromSlash(rel))
			destPath := filepath.Join(absDir, ".sim_mobile_recently_deleted", filepath.FromSlash(rel))
			ack := protocol.DeleteIntentAck{IntentID: it.ID, AssetKey: it.AssetKey}
			if rel == "" || !strings.HasPrefix(srcPath, absDir+string(os.PathSeparator)) || !strings.HasPrefix(destPath, absDir+string(os.PathSeparator)) {
				ack.Status = protocol.IntentStateFailed
				ack.Error = "invalid relative path"
				acks = append(acks, ack)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
				ack.Status = protocol.IntentStateFailed
				ack.Error = err.Error()
				acks = append(acks, ack)
				continue
			}
			if err := os.Rename(srcPath, destPath); err != nil {
				ack.Status = protocol.IntentStateFailed
				ack.Error = err.Error()
				acks = append(acks, ack)
				continue
			}
			ack.Status = protocol.IntentStateConfirmedDeleted
			acks = append(acks, ack)
		}
		ackBody, _ := json.Marshal(map[string]any{"acks": acks})
		if _, err := c.doExpect(ctx, http.MethodPost, "/api/v1/mobile/"+source.ID+"/delete-intents/ack", json.RawMessage(ackBody), 200); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		failed := 0
		for _, a := range acks {
			if a.Status != protocol.IntentStateConfirmedDeleted {
				failed++
			}
		}
		fmt.Printf("delete ack sent: %d confirmed, %d failed\n", len(acks)-failed, failed)
	}
}
