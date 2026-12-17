//go:build ios || android

package photolib

import (
	"context"

	"github.com/egoist/mygo"
)

type mygoCaller struct{}

func (mygoCaller) Call(ctx context.Context, method string, args any, reply any) error {
	return mygo.Native(PluginID).Call(ctx, method, args, reply)
}

// New returns the native-backed photo library.
func New() *Library {
	return NewWithCaller(mygoCaller{})
}
