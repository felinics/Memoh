//go:build !darwin

package release

import "os"

// Executable returns the running image's installation path.
func Executable() (string, error) { return os.Executable() }
