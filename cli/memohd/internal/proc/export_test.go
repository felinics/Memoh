//go:build linux || darwin

package proc

import "time"

// SetStartTimeout changes how long Release on p waits for the command to
// start.
func SetStartTimeout(p *Process, d time.Duration) {
	p.startTimeout = d
}
