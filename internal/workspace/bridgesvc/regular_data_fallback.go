//go:build !linux && !darwin

package bridgesvc

import (
	"io/fs"
	"os"
)

// Project collection is native-workspace only. Do not fall back to a
// link-following read on other bridge targets.
func openRegularData(_, _ string) (*os.File, error) {
	return nil, fs.ErrPermission
}
