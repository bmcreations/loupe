//go:build !darwin

package bonjour

import "context"

func startPlatform(context.Context, Options) (*Registration, error) {
	ch := make(chan struct{})
	close(ch)
	return &Registration{done: ch}, nil
}
