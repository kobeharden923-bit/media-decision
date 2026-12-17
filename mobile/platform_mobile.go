//go:build ios || android

package main

import (
	"media-decision-mobile/internal/bridge"
	"media-decision-mobile/plugins/photolib"
)

// newPlatformPhotoLibrary returns the native photo library plugin on iOS and
// Android. Importing photolib here also makes its mygo-plugin.json discoverable
// to the MyGo CLI for those targets.
func newPlatformPhotoLibrary() bridge.PhotoLibrary {
	return photolib.New()
}
