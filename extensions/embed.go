// Package extensions holds loupe's index of official extensions. It is a
// package of its own so index.json can sit at the repo root, where
// internal/extmgr reads the copy built into loupe and the remote copy on
// loupe's main branch.
package extensions

import _ "embed"

// IndexJSON is index.json: each official extension's repo, the ref loupe
// pins it to, and the port it prefers, by name.
//
//go:embed index.json
var IndexJSON []byte
