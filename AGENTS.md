# AGENTS.md

Instructions for AI coding agents working in this repository. Humans should read
[CONTRIBUTING.md](CONTRIBUTING.md) and the [AI Policy](AI-POLICY.md) to understand the expectations and rules for contributing to this project.

## Policy: read this first

Accountability for every contribution rests with a human, not with an AI tool.
Istio expects that the person you are working for:

* Has self-reviewed and fully understands every change before asking for review.
* Can explain every line you changed.
* Writes (or carefully curates) the PR description, and writes any issue, PR or review
  comments themselves.
* Discloses substantial AI use in the PR description, as described in [AI-POLICY.md](AI-POLICY.md).

As an agent, you must:

* **Never** add AI tools as authors or co-authors, and never add `Co-authored-by:`,
  `Assisted-by:` or similar trailers for AI tools to commits.
* **Never** post comments, replies or reviews on issues or PRs, or send messages on Slack or any other project channel, or otherwise impersonate the contributor.
* **Never** commit, push or open PRs unless the human explicitly asks. Leave changes in the
  working tree for human review, and never submit unreviewed output for review.
* Keep changes small and focused. Large AI-generated changes are not accepted; split work into
  pieces a human can review.
* For non-trivial changes, remind the user to discuss them with maintainers in an issue first
  and to link that issue from the PR.
* Tell the user when you are unsure, and be honest about what you did not verify or test.
* Don't invent bug impact: bug reports and fixes must state the real impact on users, or say
  that it is hypothetical.

## Project overview

Istio is an open source service mesh. Main components: Istiod (control plane, `pilot/`),
Envoy-based sidecars and gateways (`pilot/cmd/pilot-agent/`), ambient mode (ztunnel, CNI in `cni/`),
and `istioctl` / operator (`operator/`, `istioctl/`). The code is primarily Go, with YAML/Helm
charts (`manifests/`) and shell scripts. Related repos: `istio/api`, `istio/client-go`,
`istio/ztunnel`, `istio/istio.io` (docs).

## Build, test and lint

Run the smallest command that covers your change.

* Build: `make build`
* Format (run before sending a PR): `make format`
* Lint: `make lint` (or `make lint-go`, `make lint-markdown`, `make lint-yaml`)
* Unit tests: `make test`, or `go test ./path/to/pkg/...` for a single package
* Regenerate generated files: `make gen`; verify with `make gen-check`
* Integration tests live in `tests/integration/`; see `tests/integration/README.md`.

Do not hand-edit generated files (for example `*.gen.go`, `*.pb.go`, generated manifests);
change the source and run `make gen`.

## Conventions

* Follow [Effective Go](https://go.dev/doc/effective_go) and
  [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments).
  Match the style of the surrounding code.
* Package names are lowercase and match their directory. Command-line flags use dashes.
* Use the Istio `log` package (`istio.io/istio/pkg/log`), with structured labels, for logging.
  Errors and warnings must be actionable.
* Keep hot paths allocation-light; measure before and after performance optimizations.
* New Go files need the Apache license header (checked by `make lint-copyright-banner`).
* Add tests for new features and bug fixes. For integration tests use `framework.NewTest` by
  default; see the testing section of `.github/copilot-instructions.md` for the other variants.
* User-facing changes need a release note in `releasenotes/notes/`, based on `releasenotes/template.yaml`.
* Keep PR descriptions short with a concise summary at the top, and follow `.github/pull_request_template.md`.

## Domain knowledge

Before changing these areas, read the matching file in
[.github/.copilot/domain_knowledge/](.github/.copilot/domain_knowledge/): the integration test
framework, `krt`, the pilot push context, tags and revisions, `istioctl` commands, and analysis
messages. To add a new one, follow [.github/prompts/create_domain_knowledge.prompt.md](.github/prompts/create_domain_knowledge.prompt.md).

## Further reading

* [.github/copilot-instructions.md](.github/copilot-instructions.md)
* [Istio developer wiki](https://github.com/istio/istio/wiki)
