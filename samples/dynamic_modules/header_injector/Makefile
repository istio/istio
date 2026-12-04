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

HUB ?= registry.istio.io/testing
IMAGE := $(HUB)/dynamic-modules/header-injector
PLATFORMS ?= linux/amd64,linux/arm64
VERSIONS := 0.0.1 0.0.2
# Single-architecture images are published for this version only.
ARCH_VERSION := 0.0.1
ARCHES := amd64 arm64

.PHONY: build push

# Export OCI archives without publishing images.
build:
	@for version in $(VERSIONS); do \
	  docker buildx build --platform=$(PLATFORMS) --provenance=false \
	    --build-arg INJECTION_VERSION=$$version \
	    -t $(IMAGE):$$version \
	    --output type=oci,dest=header-injector-$$version.tar . || exit 1; \
	done

# Publish both versions, plus one image per architecture for testing architecture mismatches.
push:
	@for version in $(VERSIONS); do \
	  docker buildx build --platform=$(PLATFORMS) --provenance=false \
	    --build-arg INJECTION_VERSION=$$version \
	    -t $(IMAGE):$$version --push . || exit 1; \
	done
	@for arch in $(ARCHES); do \
	  docker buildx build --platform=linux/$$arch --provenance=false \
	    --build-arg INJECTION_VERSION=$(ARCH_VERSION) \
	    -t $(IMAGE):$(ARCH_VERSION)-$$arch --push . || exit 1; \
	done
