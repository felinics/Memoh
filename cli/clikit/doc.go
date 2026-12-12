// Package clikit is a standard-library toolkit for building declarative, immutable command line
// clients on top of ConnectRPC and Protobuf reflection.
//
// It provides an immutable command tree with declarative flag and argument specifications,
// stateless per-invocation POSIX-like interleaved flag parsing, grouped help generation,
// JSON Schema 2020-12 introspection, table/JSON/JSONL rendering with field projection and typed
// data/view separation, sysexits-style exit codes with actionable hints, ConnectRPC error
// formatting with per-invocation correlation identifiers, a stateless reflection-driven unary RPC
// command builder with dry-run and streaming keyset pagination, an XDG multi-profile credential
// store, an RFC 8628 device polling loop, RFC 7636 PKCE helpers, and a static tree validator.
package clikit
