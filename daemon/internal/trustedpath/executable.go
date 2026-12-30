//go:build !darwin

// Package trustedpath resolves the running executable image and checks file,
// directory, ownership, and ACL invariants across POSIX and Windows.
package trustedpath

import "os"

// Executable returns the running image's installation path.
func Executable() (string, error) { return os.Executable() }
