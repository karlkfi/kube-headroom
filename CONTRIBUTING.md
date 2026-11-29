# Contributing

This is currently a solo project, but it's structured so that both humans and AI
coding agents can work in it predictably. `CLAUDE.md` (symlinked as `AGENTS.md`)
is the agent-facing companion to this guide; the two intentionally overlap.

## Workflow

- **Feature branches + PRs.** No direct commits to `main`. Branch per task
  (`feat/…`, `fix/…`, `chore/…`, `docs/…`), push, and open a PR — CI runs there.
- **Conventional Commits**: `feat:`, `fix:`, `chore:`, `docs:`, `test:`,
  `ci:`. Keep commits small and focused; never commit knowingly-broken code.
- **Design-first.** For non-trivial work, read the [design doc](docs/design.md)
  and any relevant `docs/plan/` doc. User-facing behavior is documented in
  [`docs/runbook.md`](docs/runbook.md), [`docs/tenant-guide.md`](docs/tenant-guide.md),
  and [`docs/applicability.md`](docs/applicability.md).

## Before you open a PR

Run the one-command gate:

```sh
make check
```

It runs most of the PR gates: lint, generated-file, vendor and Helm-sync
drift, the chart lint and render, backlog lint, shellcheck, doc links,
workflow hygiene, and the unit tests (envtest). The `check:` line in the
`Makefile` is the full list. It doesn't run everything CI runs:
`govulncheck`, the golangci-lint config check (`make lint-config`), plan
hygiene, the e2e suite, and the website build (`make site-landing`, which
rejects a bare version in the landing pages, and its metadata check) run only
in CI unless you run them yourself. `shellcheck` is
skipped locally if it isn't installed. **CI is authoritative**: a green
`make check` is a strong signal, not a guarantee.

For controller changes, also run the e2e suite against a throwaway kind cluster:

```sh
make test-e2e   # never against a real dev/prod cluster
```

## Build, test, generate

| Task | Command |
|---|---|
| Fast policy unit tests | `go test ./internal/policy/` |
| Full unit tests (envtest) | `make test` |
| Regenerate CRDs/RBAC/deepcopy and sync the charts | `make manifests generate helm-sync` |
| Refresh vendored deps | `make vendor` |
| Vulnerability scan | `make govulncheck` |
| Run against current kubecontext | `make run` |

**After editing API types or `+kubebuilder:` markers**, run
`make manifests generate helm-sync` and commit the result. CI's
`generate-drift` check fails if `config/` is stale, and `verify-helm-sync`
fails if the charts' copies of the CRD, RBAC, and webhook manifests are. Never
hand-edit generated files (`**/zz_generated*.go`, `config/crd`, `config/rbac`,
`config/webhook/manifests.yaml`, `PROJECT`, and the synced files under
`charts/`).

**Dependencies are vendored.** After changing imports or `go.mod`, run
`make vendor` and commit `go.mod`, `go.sum`, and `vendor/` together; CI's
`verify-vendor` check fails otherwise.

## Backlog

Work is tracked in [`docs/queue/`](docs/queue/README.md), one file per item, and
rendered at <https://kube-headroom.dev/docs/queue/>. Pick from the top; run
`gh pr list` first (an open PR is the in-flight signal). Commit `docs/queue/`
changes in **isolated** `docs(status):` commits — never mixed with code. The
pre-commit hook (installed via `git config core.hooksPath .githooks`) enforces
this and lints the store.

## Security

Found a vulnerability? Don't open a public issue — follow
[`SECURITY.md`](SECURITY.md) (GitHub private vulnerability reporting). Changes
are expected not to regress security posture; CI runs `govulncheck` on every PR.

## Licensing

The project is licensed under the [Apache License 2.0](LICENSE). By
contributing, you agree that your contributions are licensed under the same
terms (inbound = outbound). Do **not** add per-file license/copyright headers —
the root `LICENSE` file covers the repo, and `hack/boilerplate.go.txt` is
deliberately empty so generated files stay header-free.
