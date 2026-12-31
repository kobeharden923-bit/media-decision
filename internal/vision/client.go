package vision

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"media-decision/internal/jsonline"
)

// AnalyzeResult is the per-asset output from the Apple Vision helper.
type AnalyzeResult struct {
	PersonCount   int
	FaceCount     int
	MaxFaceArea   float64
	Sharpness     float64
	Brightness    float64
	OCRText       string
	FeatureDim    int
	FeatureVecB64 string
	LatencyMs     int
}

// Analyzer abstracts the native Vision helper so tests and non-macOS builds can
// inject mocks or disabled implementations.
type Analyzer interface {
	Available() bool
	Analyze(ctx context.Context, framePaths []string) (AnalyzeResult, error)
	Close() error
}

// ResolveHelperBinary searches DECISION_VISION_HELPER, next to the Hub binary,
// and ./bin/vision-helper. It returns "" on non-macOS or when unavailable.
func ResolveHelperBinary() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	candidates := make([]string, 0, 3)
	if v := os.Getenv("DECISION_VISION_HELPER"); v != "" {
		candidates = append(candidates, v)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "vision-helper"))
	}
	candidates = append(candidates, filepath.Join(".", "bin", "vision-helper"))
	for _, c := range candidates {
		if jsonline.IsExecutableFile(c) {
			return c
		}
	}
	return ""
}

// NewDisabledAnalyzer returns an Analyzer that always reports unavailable.
func NewDisabledAnalyzer() Analyzer {
	return &SubprocessAnalyzer{}
}

type helperResponse struct {
	ID            string  `json:"id"`
	OK            bool    `json:"ok"`
	Version       string  `json:"version"`
	Platform      string  `json:"platform"`
	Error         string  `json:"error"`
	PersonCount   int     `json:"person_count"`
	FaceCount     int     `json:"face_count"`
	MaxFaceArea   float64 `json:"max_face_area"`
	Sharpness     float64 `json:"sharpness"`
	Brightness    float64 `json:"brightness"`
	OCRText       string  `json:"ocr_text"`
	FeatureDim    int     `json:"feature_dim"`
	FeatureVecB64 string  `json:"feature_vec_b64"`
	LatencyMs     int     `json:"latency_ms"`
}

// SubprocessAnalyzer manages a small pool of persistent vision-helper
// subprocesses. Each process serves one JSON line request at a time and is
// restarted automatically after an unexpected EOF or I/O error.
type SubprocessAnalyzer struct {
	binary string
	client *jsonline.Client
}

// NewSubprocessAnalyzer creates an analyzer for binary. Pass "" to resolve the
// helper automatically via ResolveHelperBinary.
func NewSubprocessAnalyzer(binary string) *SubprocessAnalyzer {
	if binary == "" {
		binary = ResolveHelperBinary()
	}
	client := jsonline.NewClient(jsonline.Config{
		BuildCmd: func() (*exec.Cmd, error) {
			if binary == "" {
				return nil, errors.New("vision helper binary unavailable")
			}
			return exec.Command(binary), nil
		},
		PoolSize:   2,
		BufferSize: 64 * 1024,
		Label:      "vision helper",
	})
	return &SubprocessAnalyzer{binary: binary, client: client}
}

func (a *SubprocessAnalyzer) Available() bool {
	return a != nil && runtime.GOOS == "darwin" && a.binary != "" && jsonline.IsExecutableFile(a.binary)
}

// Analyze sends one analyze command to an available helper process.
func (a *SubprocessAnalyzer) Analyze(ctx context.Context, framePaths []string) (AnalyzeResult, error) {
	if !a.Available() || a.client == nil {
		return AnalyzeResult{}, errors.New("vision helper unavailable")
	}
	var hr helperResponse
	if err := a.client.Do(ctx, map[string]any{"op": "analyze", "paths": framePaths}, &hr); err != nil {
		return AnalyzeResult{}, err
	}
	return AnalyzeResult{
		PersonCount:   hr.PersonCount,
		FaceCount:     hr.FaceCount,
		MaxFaceArea:   hr.MaxFaceArea,
		Sharpness:     hr.Sharpness,
		Brightness:    hr.Brightness,
		OCRText:       hr.OCRText,
		FeatureDim:    hr.FeatureDim,
		FeatureVecB64: hr.FeatureVecB64,
		LatencyMs:     hr.LatencyMs,
	}, nil
}

// Close terminates all helper processes and waits for in-flight calls.
func (a *SubprocessAnalyzer) Close() error {
	if a == nil || a.client == nil {
		return nil
	}
	return a.client.Close()
}

// DecodeFeatureVecBytes decodes the helper's base64 little-endian vector.
func DecodeFeatureVecBytes(featureVecB64 string) []byte {
	if featureVecB64 == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(featureVecB64)
	if err != nil {
		return nil
	}
	return b
}
