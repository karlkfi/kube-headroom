//go:build tools

// Package promtool pins the promtool version `make prometheus-rules-test` runs.
// It is a module of its own, not part of tools/go.mod, because Prometheus's
// dependency graph would otherwise move the versions shared with helm and
// golangci-lint.
package promtool

import (
	_ "github.com/prometheus/prometheus/cmd/promtool"
)
