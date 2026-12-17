//go:build !ios && !android

package main

import "media-decision-mobile/internal/bridge"

// newPlatformPhotoLibrary returns the fallback in-memory photo library for
// desktop development and Go tests. Native iOS/Android implementations live
// in platform_mobile.go + plugins/photolib behind the same interface.
func newPlatformPhotoLibrary() bridge.PhotoLibrary {
	return bridge.NewMockPhotoLibrary()
}
