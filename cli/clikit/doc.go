// Package clikit is a dependency-light toolkit for building command line clients on top of the
// standard library flag package and ConnectRPC.
//
// It provides a command tree with interleaved flag parsing, global flags shared by every leaf,
// table and JSON output rendering, sysexits-style exit codes, ConnectRPC error formatting with
// request correlation identifiers, a reflection-driven unary RPC command builder with keyset
// pagination, an XDG multi-profile credential store written atomically with 0600 permissions,
// a system browser opener, and RFC 7636 PKCE helpers.
package clikit
