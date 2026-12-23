FROM --platform=$BUILDPLATFORM rust:1.100-bookworm AS build
# Released versions of Envoy's Rust SDK generate their ABI bindings with bindgen, which needs libclang.
RUN apt-get update && apt-get install -y --no-install-recommends \
      libclang-dev \
      gcc-aarch64-linux-gnu gcc-x86-64-linux-gnu \
      libc6-dev-arm64-cross libc6-dev-amd64-cross \
    && rm -rf /var/lib/apt/lists/* \
    && rustup target add x86_64-unknown-linux-gnu aarch64-unknown-linux-gnu
WORKDIR /work
COPY . .
ARG INJECTION_VERSION=0.0.1
RUN cargo test --locked --lib
ARG TARGETARCH
ENV CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER=x86_64-linux-gnu-gcc \
    CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc
RUN case "$TARGETARCH" in \
      amd64) target=x86_64-unknown-linux-gnu ;; \
      arm64) target=aarch64-unknown-linux-gnu ;; \
      *) exit 1 ;; \
    esac \
    && cargo build --locked --release --target "$target" \
    && cp "target/$target/release/libheader_injector.so" /plugin.so
FROM scratch
COPY --from=build /plugin.so /plugin.so
