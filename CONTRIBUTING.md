# Contributing

`flux-drift-webhook` adopts the [FluxCD](https://github.com/fluxcd) community's contribution
conventions so the project can hold the same Go-quality bar.

## Developer Certificate of Origin (DCO)
Every commit MUST be signed off, certifying the [DCO](https://developercertificate.org/):

```sh
git commit -s -m "Short imperative subject"
```

This adds a `Signed-off-by: Your Name <you@example.com>` trailer. Only a human may sign off.
AI assistants MUST NOT add `Signed-off-by` or `Co-authored-by` — they disclose with an
`Assisted-by: <agent>/<model>` trailer instead (see [`AGENTS.md`](AGENTS.md)).

## Commit messages
- Follow [Conventional Commits](https://www.conventionalcommits.org/): `type(scope): subject`,
  where `type` is one of `feat`, `fix`, `docs`, `refactor`, `test`, `chore`.
- Subject: imperative mood, ≤ 50 characters, no trailing period ("add" not "added").
- Blank line, then a body wrapped at 72 characters explaining **what** and **why**.
- No issue/PR @mentions in the message; reference them in the pull-request description.

## Code conventions
- Follow [Go Code Review Comments](https://github.com/golang/go/wiki/CodeReviewComments).
- Document every exported identifier; keep functions small and focused.
- Every `.go` file carries the Apache-2.0 header (`hack/boilerplate.go.txt`).
- Add tests for new behaviour; preserve existing admission decisions and metrics (regression tests).

## Before you submit
```sh
make verify   # fmt + vet + tidy + generate + lint (Go, workflows, shell, Dockerfile) + build + test + coverage floor + manifests + clean-tree check
```
`make verify` must pass with a clean working tree (including unit tests and the coverage floor,
PrometheusRule alert contract tests, `golangci-lint`, the workflow, shell and Dockerfile linters
when installed — actionlint always; zizmor, shellcheck and hadolint are skipped with a message if
absent — Kustomize `kubeconform`, and the Helm suite `./hack/test-helm-chart.sh`). GitHub Actions
additionally gates on `govulncheck`, `fuzz-smoketest`, `verify-codegen`, the envtest
`test-integration` matrix (Kubernetes 1.30 floor and latest minor), `manifests`/`helm`
(`kubeconform`), `e2e` (kind audit + enforce + Helm chart suite), `workflow-lint`, `shell-lint`,
`docker-lint`, CodeQL, dependency review, and a multi-arch `build` with a Trivy scan of the image.
`make ci` runs the full local gate. See [`DEVELOPMENT.md`](DEVELOPMENT.md) for the local workflow.

Changes to behaviour move the documentation in the same pull request: `AGENTS.md` for
architecture, decisions and tables, `README.md` and the chart README for operators, `SECURITY.md`
when a guarantee or a limit changes, and an entry under `[Unreleased]` in `CHANGELOG.md`.

## Pull request process
1. Branch from `main` (direct pushes to `main` are not allowed).
2. Make focused commits (signed off).
3. Open a pull request; ensure CI is green.
4. Address review feedback; squash and rebase on `main` before merge (no merge commits).
