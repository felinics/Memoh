package connect

import "time"

// SetHandshakeTimeout replaces the time limit of the handshake.
func (d *Dialer) SetHandshakeTimeout(limit time.Duration) { d.handshakeTimeout = limit }

// SetHeartbeat replaces the heartbeat interval and the limit for the time without a message from the server.
func (d *Dialer) SetHeartbeat(interval, silenceLimit time.Duration) {
	d.heartbeatInterval, d.silenceLimit = interval, silenceLimit
}
