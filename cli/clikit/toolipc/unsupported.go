//go:build !linux && !darwin

package toolipc

import "context"

// Serve rejects local tool delegation on unsupported platforms.
func Serve(context.Context, Handler) (string, func(), error) {
	return "", nil, ErrUnavailable
}

func exchange(context.Context, string) (Grant, error) {
	return Grant{}, ErrUnavailable
}
