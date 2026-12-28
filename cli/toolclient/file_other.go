//go:build !unix

package toolclient

import "os"

func openLocalRegular(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // Reads local user-specified --file in the user's own terminal.
}
