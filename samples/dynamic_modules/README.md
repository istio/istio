# DynamicModule integration-test fixture

`header_injector` is the native counterpart to `samples/wasm_modules/header_injector`.
It adds the request header `x-req-dynamic-injection` and a response header whose
name is taken from the `responseHeader` field of the plugin config. Both contain
the compiled version (`0.0.1` or `0.0.2`), which identifies the loaded binary.
The module rejects a plugin config without that field, so the response header
also verifies that the filter config was distributed to the module correctly:

```yaml
dynamicModule:
  pluginName: header-injector
  pluginConfig:
    responseHeader: x-resp-dynamic-injection
```

The module uses Envoy's Rust dynamic modules SDK, which `header_injector/Cargo.toml`
pins to an Envoy release. The Docker build runs the unit tests with the SDK's mocks
and cross-compiles a Rust `cdylib`. OCI images contain `/plugin.so` in their final
layer and include explicit Linux architecture metadata.

Image tags do not include the proxy revision: proxy revisions change frequently,
while Envoy keeps the dynamic modules ABI compatible across releases, so a
published image keeps working with newer proxies. Under Envoy's
[ABI compatibility policy](https://github.com/envoyproxy/envoy/blob/main/source/extensions/dynamic_modules/abi/abi.h),
anything that has shipped in an Envoy release is never changed in place, and is
deprecated for at least four releases before it is removed. Envoy also loads a
module built against a different ABI version, logging a warning.

That guarantee does not cover Envoy's main branch: anything added since the last
release may be renamed or removed without notice. A module imports every callback
its SDK declares, whether it uses it or not, so a module built against an SDK
from Envoy's main branch can fail to load with an `undefined symbol` error after
the next proxy update. This is why the SDK is pinned to a release, and not to the
Envoy commit the proxy is built from.

Rebuild and republish the images only when the module itself changes or when
Envoy breaks a part of the ABI that the module imports. Such a break also makes the
integration tests that load these images fail.

Before rebuilding, update the pinned SDK to the newest Envoy release that the
proxy revision in `istio.deps` includes. For a proxy built from Envoy `1.N.0-dev`
that is the newest `v1.(N-1).x` release:

```sh
samples/dynamic_modules/header_injector/update_envoy_sdk.sh
```

The script updates `Cargo.toml` and `Cargo.lock`, and needs `cargo` and `git`. Commit both files.

To build amd64/arm64 OCI archives without publishing:

```sh
make -C samples/dynamic_modules/header_injector build
```

To publish fixtures to a test registry:

```sh
make -C samples/dynamic_modules/header_injector push HUB=localhost:5000/testing
```

This publishes the multi-platform images `0.0.1` and `0.0.2`, plus the
single-architecture images `0.0.1-amd64` and `0.0.1-arm64`. The latter are meant
for testing that an agent rejects a module built for another architecture: a test
uses the image that does not match the architecture of its cluster.

Nothing is published automatically. `HUB` defaults to `registry.istio.io/testing`,
so `make push` without arguments publishes to
`registry.istio.io/testing/dynamic-modules/header-injector`.
