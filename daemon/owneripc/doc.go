// Package owneripc implements the bounded local HTTP/JSON control protocol
// between the local Memoh daemon and same-user CLI clients.
//
// The transport stays strictly local (Unix domain sockets on Linux and macOS,
// user-scoped Named Pipes on Windows) and verifies OS peer credentials and
// private filesystem permissions on every connection. It never proxies
// arbitrary upstream URLs, RPC methods, or request bodies, and never exposes
// long-lived grants or internal link tickets.
package owneripc
