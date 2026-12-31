# Pilot PushContext

This document explains the purpose, construction, and usage of the `PushContext` in Istio's Pilot component, focusing on how it is built and transformed into xDS messages for Envoy proxies.

## Introduction

`PushContext` is a core data structure in Istio Pilot that encapsulates the full state required to generate configuration for Envoy proxies. It is central to the process of translating Istio's high-level configuration into concrete xDS resources delivered to Envoy.

## Conceptual Overview

- `PushContext` represents a snapshot of the mesh configuration at a point in time.
- It is constructed during a push event (e.g., config change, endpoint update).
- The context is used to generate xDS resources (Clusters, Listeners, Routes, Endpoints) for all connected Envoy proxies.
- It enables efficient, consistent, and parallelized config generation.

## Implementation Architecture

1. **Trigger**: A config/event change triggers a push in Pilot.
2. **Construction**: Pilot builds a new `PushContext` by aggregating mesh config, service registry, endpoints, and policies.
3. **xDS Generation**: The `PushContext` is passed to xDS generators, which produce Envoy resources.
4. **Delivery**: xDS resources are sent to Envoy via the discovery service.

### Key Relationships

- `PushContext` is owned by the `Environment` (`model.Environment` in `pilot/pkg/model/context.go`, via `SetPushContext`/`PushContext()`).
- xDS generators (e.g., `CdsGenerator`, `LdsGenerator`) consume `PushContext`.
- Each debounced push creates a new `PushContext` (`DiscoveryServer.initPushContext` in `pilot/pkg/xds/discovery.go`), while non-debounced pushes (immediate EDS/WDS updates) reuse the current one; an incremental push reuses unchanged state from the previous one, while a `Forced` request rebuilds it fully.
- A `PushRequest` (`pilot/pkg/model/push_context.go`) describes what triggered the push (e.g. `ConfigsUpdated`) and is passed to generators alongside the `PushContext`.

## Code Implementation

### Construction

```go
// From pilot/pkg/model/push_context.go
func (ps *PushContext) InitContext(env *Environment, oldPushContext *PushContext, pushReq *PushRequest) {
    ps.Mesh = env.Mesh()
    ps.Networks = env.MeshNetworks()
    ps.initDefaultExportMaps()
    // Full rebuild, or incremental update from the previous PushContext
    if pushReq == nil || oldPushContext == nil || !oldPushContext.InitDone.Load() || pushReq.Forced {
        ps.createNewContext(env) // initServiceRegistry, initVirtualServices, initDestinationRules, ...
    } else {
        ps.updateContext(env, oldPushContext, pushReq)
    }
    // ...
    ps.InitDone.Store(true)
}
```

### Usage in xDS Generation

```go
// From pilot/pkg/model/context.go
type XdsResourceGenerator interface {
    Generate(proxy *Proxy, w *WatchedResource, req *PushRequest) (Resources, XdsLogDetails, error)
}
// Implementations (CdsGenerator, LdsGenerator, EdsGenerator, ...) in pilot/pkg/xds/
// read the current PushContext via req.Push (e.g. endpoints.NewEndpointBuilder(clusterName, proxy, push)).
```

## Key Interfaces/Models

- `PushContext` and `PushRequest` structs: `pilot/pkg/model/push_context.go`
- `Environment`: Holds the current mesh state, owns `PushContext` (`pilot/pkg/model/context.go`)
- xDS Generators: `pilot/pkg/xds/` (`cds.go`, `lds.go`, `rds.go`, `eds.go`, ...)

## Example Use Cases

1. **Config Change**: User updates a VirtualService. Pilot triggers a push, builds a new `PushContext`, and generates new xDS resources for affected Envoys.
2. **Endpoint Update**: Kubernetes endpoint changes. Pilot updates the service registry, builds a new `PushContext`, and pushes updated endpoints to Envoy.

## Best Practices

- Always use the current `PushContext` for xDS generation to ensure consistency.
- Avoid mutating `PushContext` after construction; treat it as immutable.
- Use `PushContext` methods to access mesh state (services, virtual services, etc.) instead of accessing raw data.
- Profile and optimize `PushContext` construction for large meshes.

## Related Components

- [krt_package.md](krt_package.md): Declarative collections used by newer controllers.
- [istio_tags_and_revisions.md](istio_tags_and_revisions.md): Revisions and tags determine which proxies a control plane pushes to.
