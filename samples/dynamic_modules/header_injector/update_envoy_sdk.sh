#!/bin/bash

# Copyright Istio Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Pins Envoy's dynamic modules SDK in Cargo.toml and Cargo.lock to the newest Envoy release that
# the proxy revision in istio.deps already includes. Set PROXY_REPO_SHA to use another proxy revision.
#
# The SDK is pinned to a release, not to the Envoy commit the proxy was built from, because Envoy
# only keeps the dynamic modules ABI stable once it has shipped in a release. Callbacks added on
# Envoy's main branch since the last release may be renamed or removed without notice, and a
# module imports every callback its SDK declares, used or not, so one built against an unreleased
# SDK can stop loading on the next proxy update. A module built against a release keeps loading on
# newer proxies for at least four Envoy releases.
# Requires cargo and git.

set -euo pipefail

SAMPLE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ISTIO_DEPS="${SAMPLE_DIR}/../../../istio.deps"
ENVOY_REPO="https://github.com/envoyproxy/envoy"

PROXY_REPO_SHA="${PROXY_REPO_SHA:-$(grep PROXY_REPO_SHA "${ISTIO_DEPS}" -A 4 | grep lastStableSHA | cut -f 4 -d '"')}"
ENVOY_SHA="$(curl -fsSL "https://raw.githubusercontent.com/istio/proxy/${PROXY_REPO_SHA}/MODULE.bazel" |
  sed -n 's/^ENVOY_SHA = "\([a-f0-9]\{40\}\)"/\1/p')"
if [[ -z "${ENVOY_SHA}" ]]; then
  echo "Unable to find the Envoy commit used by proxy ${PROXY_REPO_SHA}" >&2
  exit 1
fi

# A build of Envoy's main branch (1.N.0-dev) includes every release up to 1.(N-1). A release
# branch build (1.N.P-dev with P > 0) and a release build (1.N.P) already include 1.N. Patch
# releases do not change the ABI, so take the newest one.
ENVOY_VERSION="$(curl -fsSL "https://raw.githubusercontent.com/envoyproxy/envoy/${ENVOY_SHA}/VERSION.txt")"
if [[ ! "${ENVOY_VERSION}" =~ ^([0-9]+)\.([0-9]+)\.[0-9]+(-dev)?$ ]]; then
  echo "Unexpected Envoy version ${ENVOY_VERSION} at ${ENVOY_SHA}" >&2
  exit 1
fi
MAJOR="${BASH_REMATCH[1]}"
MINOR="${BASH_REMATCH[2]}"
if [[ "${ENVOY_VERSION}" == *.0-dev ]]; then
  MINOR=$((MINOR - 1))
fi
ENVOY_TAG="$(git ls-remote --tags --refs "${ENVOY_REPO}" "v${MAJOR}.${MINOR}.*" |
  sed 's|.*refs/tags/||' | sort -V | tail -n 1)"
if [[ -z "${ENVOY_TAG}" ]]; then
  echo "Unable to find an Envoy v${MAJOR}.${MINOR} release" >&2
  exit 1
fi

cd "${SAMPLE_DIR}"
sed -i.bak -E "s/(rev|tag) = \"[^\"]+\"/tag = \"${ENVOY_TAG}\"/" Cargo.toml
rm Cargo.toml.bak
# Resolve the new release and record its commit in Cargo.lock.
cargo update -p envoy-proxy-dynamic-modules-rust-sdk

echo "Pinned the Envoy SDK to ${ENVOY_TAG}, the newest release included in proxy ${PROXY_REPO_SHA} (Envoy ${ENVOY_VERSION})"
