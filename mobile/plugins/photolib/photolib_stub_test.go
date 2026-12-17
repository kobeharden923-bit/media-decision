//go:build !ios && !android

package photolib

import (
	"context"
	"errors"
	"testing"

	"media-decision-mobile/internal/bridge"
)

func TestStubReportsUnsupported(t *testing.T) {
	lib := New()
	if _, err := lib.RequestPermission(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("RequestPermission err=%v want ErrUnsupported", err)
	}
	if _, err := lib.ScanAssets(context.Background(), bridge.ScanRequest{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ScanAssets err=%v want ErrUnsupported", err)
	}
	if _, _, err := lib.GetFrames(context.Background(), bridge.FramesRequest{LocalID: "x"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("GetFrames err=%v want ErrUnsupported", err)
	}
	if _, err := lib.TrashAssets(context.Background(), []string{"x"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("TrashAssets err=%v want ErrUnsupported", err)
	}
}
