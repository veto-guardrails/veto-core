module veto-gateway

go 1.25.0

require (
	github.com/go-chi/chi/v5 v5.3.1
	github.com/hashicorp/golang-lru/v2 v2.0.7
	github.com/redis/go-redis/v9 v9.21.0
	github.com/veto-guardrails/veto-core/config v0.0.0-00010101000000-000000000000
	golang.org/x/crypto v0.54.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	go.uber.org/atomic v1.11.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
)

// Sibling-module replace: gateway and config live in the same git repo
// but use separate go.mods (no top-level module at veto-core root). This
// makes the local source the build dependency — no version dance.
replace github.com/veto-guardrails/veto-core/config => ../config
