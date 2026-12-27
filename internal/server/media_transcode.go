package server

import (
	"bytes"
	"context"
	"fmt"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"media-decision/internal/protocol"
)

// ImageTranscodeFunc converts an input image file into a JPEG output file.
// Tests may inject a deterministic implementation via Server.ImageTranscoder.
type ImageTranscodeFunc func(ctx context.Context, srcPath, dstPath string) error

var transcodeImageExts = map[string]bool{
	".heic": true,
	".heif": true,
	".dng":  true,
	".cr2":  true,
	".nef":  true,
	".arw":  true,
	".orf":  true,
	".rw2":  true,
	".raf":  true,
}

var transcodeImageMIMETypes = map[string]bool{
	"image/heic":            true,
	"image/heif":            true,
	"image/heic-sequence":   true,
	"image/heif-sequence":   true,
	"image/dng":             true,
	"image/x-dng":           true,
	"image/x-adobe-dng":     true,
	"image/x-canon-cr2":     true,
	"image/x-canon-cr3":     true,
	"image/x-nikon-nef":     true,
	"image/x-sony-arw":      true,
	"image/x-olympus-orf":   true,
	"image/x-panasonic-rw2": true,
	"image/x-fuji-raf":      true,
}

var heifBrands = [][]byte{
	[]byte("heic"), []byte("heix"), []byte("hevc"),
	[]byte("hevx"), []byte("mif1"), []byte("msf1"),
}

func normalizeMIMETypeForCheck(ct string) string {
	ct = strings.TrimSpace(strings.ToLower(ct))
	if ct == "" {
		return ""
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return strings.ToLower(mt)
	}
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct
}

func isIncompatibleImageExt(name string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(name)))
	if ext == "" {
		return false
	}
	return transcodeImageExts[ext]
}

func isIncompatibleImageContentType(ct string) bool {
	return transcodeImageMIMETypes[normalizeMIMETypeForCheck(ct)]
}

// isHEIFMagic detects ISO-BMFF HEIF/HEIC major or compatible brands in the
// first 32 bytes.
func isHEIFMagic(header []byte) bool {
	if len(header) < 12 {
		return false
	}
	if string(header[4:8]) != "ftyp" {
		return false
	}
	limit := len(header)
	if limit > 32 {
		limit = 32
	}
	tail := header[8:limit]
	for _, brand := range heifBrands {
		if bytes.Contains(tail, brand) {
			return true
		}
	}
	return false
}

func shouldTranscodeImage(r *http.Request, asset *protocol.Asset, contentType string, header []byte) bool {
	if asset == nil || asset.MediaType != protocol.MediaTypeImage {
		return false
	}
	if r == nil {
		return false
	}
	if r.URL.Query().Get("raw") == "1" {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Range")) != "" {
		return false
	}
	if isIncompatibleImageExt(asset.Filename) || isIncompatibleImageExt(asset.AssetKey) {
		return true
	}
	if isIncompatibleImageContentType(contentType) {
		return true
	}
	return isHEIFMagic(header)
}

func safeTranscodeInputExt(name string) string {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(name)))
	if ext == "" || len(ext) > 8 {
		return ".img"
	}
	for _, c := range ext[1:] {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return ".img"
		}
	}
	return ext
}

// defaultImageTranscode uses macOS sips (original resolution, JPEG q92) and
// falls back to ffmpeg when sips is unavailable or fails.
func defaultImageTranscode(ctx context.Context, srcPath, dstPath string) error {
	var lastErr error
	if sipsPath, err := exec.LookPath("sips"); err == nil {
		cmd := exec.CommandContext(ctx, sipsPath, "-s", "format", "jpeg", "-s", "formatOptions", "92", srcPath, "--out", dstPath)
		if err := cmd.Run(); err == nil {
			if st, se := os.Stat(dstPath); se == nil && st.Size() > 0 {
				return nil
			}
			lastErr = fmt.Errorf("sips produced empty output")
		} else {
			lastErr = err
		}
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		if lastErr != nil {
			return fmt.Errorf("image transcode failed: %v; ffmpeg unavailable: %v", lastErr, err)
		}
		return fmt.Errorf("ffmpeg unavailable: %w", err)
	}
	cmd := exec.CommandContext(ctx, ffmpegPath, "-y", "-v", "error", "-i", srcPath, "-frames:v", "1", "-q:v", "2", dstPath)
	if err := cmd.Run(); err != nil {
		if lastErr != nil {
			return fmt.Errorf("image transcode failed: sips=%v ffmpeg=%v", lastErr, err)
		}
		return err
	}
	if st, se := os.Stat(dstPath); se != nil || st.Size() == 0 {
		return fmt.Errorf("ffmpeg produced empty transcode output")
	}
	return nil
}

func (s *Server) runImageTranscode(ctx context.Context, srcPath, dstPath string) error {
	transcode := s.ImageTranscoder
	if transcode == nil {
		transcode = defaultImageTranscode
	}
	return transcode(ctx, srcPath, dstPath)
}

// transcodeImageFile converts an on-disk incompatible image into JPEG bytes
// using a temporary output file which is removed immediately.
func (s *Server) transcodeImageFile(ctx context.Context, srcPath string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "md-transcode-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	outPath := filepath.Join(dir, "output.jpg")
	if err := s.runImageTranscode(ctx, srcPath, outPath); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("transcode produced empty output")
	}
	return data, nil
}

// transcodeImageBytes writes raw image bytes to a temporary input file,
// converts it to JPEG via the configured transcoder, and returns JPEG bytes.
func (s *Server) transcodeImageBytes(ctx context.Context, raw []byte, srcName string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "md-transcode-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	inPath := filepath.Join(dir, "input"+safeTranscodeInputExt(srcName))
	if err := os.WriteFile(inPath, raw, 0600); err != nil {
		return nil, err
	}
	outPath := filepath.Join(dir, "output.jpg")
	if err := s.runImageTranscode(ctx, inPath, outPath); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("transcode produced empty output")
	}
	return data, nil
}

// writeTranscodedJPEGResponse writes a complete transcoded JPEG response with
// accurate Content-Length, ETag and cache headers (used by mobile streams).
func writeTranscodedJPEGResponse(w http.ResponseWriter, r *http.Request, asset *protocol.Asset, data []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	if asset != nil && asset.Fingerprint != "" {
		w.Header().Set("ETag", fmt.Sprintf("\"%s\"", asset.Fingerprint))
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
