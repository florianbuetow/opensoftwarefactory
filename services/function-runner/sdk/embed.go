package sdk

import _ "embed"

// Source is the exact Go source of the guest SDK injected into every function build workspace.
//
//go:embed sdk.go
var Source string
