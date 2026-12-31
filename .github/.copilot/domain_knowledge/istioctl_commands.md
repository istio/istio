# istioctl

This document provides an overview of `istioctl`, including its command structure and the configuration sources it can read from.

## Introduction

`istioctl` is the primary command-line tool for interacting with Istio. It enables users to install, configure, analyze, and debug Istio resources and the service mesh.

## Conceptual Overview

- `istioctl` provides a rich set of subcommands for installation, validation, analysis, debugging, and traffic management.
- It can operate on both live Kubernetes clusters and local configuration files.
- The tool is extensible, with new commands and analyzers added as Istio evolves.

## Implementation Architecture

1. **Command Structure**: Built using the Cobra library, `istioctl` organizes commands hierarchically (root command, subcommands, flags).
2. **Configuration Sources**: Commands can read from live clusters, local files, or stdin.
3. **Execution Flow**: Each command parses input, loads configuration, performs the requested operation, and outputs results to stdout or files.

### Key Relationships
- Subcommands are registered in the root command (`istioctl/cmd/root.go`).
- Subcommand logic lives in packages under `istioctl/pkg/` (e.g. `analyze`, `proxyconfig`, `tag`, `waypoint`, `precheck`); `istioctl/cmd/` holds the root command and `istioctl/cmd/istioctl/main.go`.
- `install`, `upgrade`, `uninstall` and `manifest` are implemented in `operator/cmd/mesh/`.
- The analyzers themselves live in `pkg/config/analysis/analyzers/`.
- Less stable commands are grouped under `istioctl experimental`, (aliases `x`, `exp`); `seeExperimentalCmd` in `root.go` registers root-level stubs (e.g. `authz`) that only return an error pointing to the experimental command.

## Code Implementation

### Command Structure Example

```go
// From istioctl/cmd/root.go
rootCmd := &cobra.Command{
    Use:   "istioctl",
    Short: "Istio control interface.",
}

rootCmd.AddCommand(proxyconfig.ProxyConfig(ctx))
rootCmd.AddCommand(analyze.Analyze(ctx))
rootCmd.AddCommand(mesh.InstallCmd(ctx))
... // other subcommands
```

### Reading Configuration Sources

- **Kubernetes Cluster**: Most commands default to reading from the current kubeconfig context.
- **YAML Files**: `istioctl analyze` takes files or directories as positional arguments; `install`, `manifest generate` and `validate` use `-f`/`--filename`.
- **Stdin**: Use `-` (e.g. `istioctl analyze -`) or `-f -` to read from standard input.
- **URLs**: Not supported as input; `analyze`, `validate`, `install` and `manifest generate` read only local paths or stdin.

#### Example: Analyzing a Local File

```bash
istioctl analyze my-config.yaml
istioctl analyze --use-kube=false my-config.yaml   # without contacting a cluster
```

#### Example: Analyzing Live Cluster State

```bash
istioctl analyze -A
```

#### Example: Installing with a Profile and Overrides

```bash
istioctl install --set profile=demo --set values.global.hub=myrepo --skip-confirmation
```

## Key Interfaces/Models

- Cobra command structure: `istioctl/cmd/root.go`, `istioctl/cmd/`
- Analyze command: `istioctl/pkg/analyze/analyze.go`; analyzer framework: `pkg/config/analysis/`
- Install/upgrade/uninstall: `operator/cmd/mesh/`
- CLI context and kube client (kubeconfig/context flags): `istioctl/pkg/cli/`
- Shared helpers: `istioctl/pkg/util/`

## Example Use Cases

- Installing Istio with custom configuration
- Validating and analyzing configuration before deployment
- Inspecting and debugging proxy configuration
- Upgrading or uninstalling Istio

## Best Practices

- Use `istioctl analyze` before applying changes to catch issues early.
- Prefer local file analysis in CI/CD for fast feedback.
- Use explicit kubeconfig and context flags for multi-cluster environments.
- Keep `istioctl` up to date with your control plane version.

## Related Components

- [Analysis Messages](istio_analysis_messages.md): Diagnostics produced by `istioctl analyze`
