//go:build !ios && !android

package photolib

import "context"

type unsupportedCaller struct{}

func (unsupportedCaller) Call(ctx context.Context, method string, args any, reply any) error {
	return ErrUnsupported
}

// New returns a Library whose methods report ErrUnsupported on desktop.
func New() *Library {
	return NewWithCaller(unsupportedCaller{})
}
