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

# Pins Envoy's dynamic modules SDK in Cargo.toml and Cargo.lock to the Envoy commit that the
# proxy revision in istio.deps was built from. Set PROXY_REPO_SHA to use another proxy revision.
# Requires cargo.

set -euo pipefail

SAMPLE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ISTIO_DEPS="${SAMPLE_DIR}/../../../istio.deps"

PROXY_REPO_SHA="${PROXY_REPO_SHA:-$(grep PROXY_REPO_SHA "${ISTIO_DEPS}" -A 4 | grep lastStableSHA | cut -f 4 -d '"')}"
ENVOY_SHA="$(curl -fsSL "https://raw.githubusercontent.com/istio/proxy/${PROXY_REPO_SHA}/MODULE.bazel" |
  sed -n 's/^ENVOY_SHA = "\([a-f0-9]\{40\}\)"/\1/p')"
if [[ -z "${ENVOY_SHA}" ]]; then
  echo "Unable to find the Envoy commit used by proxy ${PROXY_REPO_SHA}" >&2
  exit 1
fi

cd "${SAMPLE_DIR}"
sed -i.bak "s/rev = \"[a-f0-9]\{40\}\"/rev = \"${ENVOY_SHA}\"/" Cargo.toml
rm Cargo.toml.bak
# Resolve the new commit and record it in Cargo.lock, keeping the other locked versions.
cargo fetch

echo "Pinned the Envoy SDK to ${ENVOY_SHA}, used by proxy ${PROXY_REPO_SHA}"
