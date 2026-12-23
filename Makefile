# Copyright 2016 The Kubernetes Authors.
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

#
# `make help` will show commonly used targets.
#

# Golang package.
PKG := k8s.io/ingress-gce

# List of binaries to build. You must have a matching Dockerfile.BINARY
# for each BINARY.
# TODO(bannai):  404-server will be deprecated by 404-server-with-metrics in a follow-on checkin
CONTAINER_BINARIES ?= \
	404-server \
	404-server-with-metrics \
	echo \
	fuzzer \
	glbc \
	psc-e2e-test \
	neg-e2e-test \
	ingress-controller-e2e-test \
	check-gke-ingress

# Latest commit hash for current branch.
GIT_COMMIT := $(shell git rev-parse HEAD)

# Push to the staging registry.
REGISTRY ?= gcr.io/k8s-image-staging

ARCH ?= amd64
OS ?= linux
ALL_ARCH := amd64

# Image to use for building.
BUILD_IMAGE ?= golang:1.27.5
# Containers will be named: $(CONTAINER_PREFIX)-$(BINARY)-$(ARCH):$(VERSION).
CONTAINER_PREFIX ?= ingress-gce

# This version-strategy uses git tags to set the version string
VERSION ?= $(shell git describe --tags --always --dirty)

# Set to 1 to print more verbose output from the build.
VERBOSE ?= 1

# Include standard build rules.
include build/rules.mk

# Multi-arch buildx rules for the L4 LB and NEG controller images
# (l4lb-controller, neg-controller). Must come after rules.mk so that `all`
# stays the default target.
include build/l4lbnegrules.mk

# Additional rule to build an image of glbc for e2e testing.
# TODO(rramkumar): Find a way not to use "latest" as the tag.
push-e2e:
	@$(MAKE) --no-print-directory containers push

# update generated code
.PHONY: generate
generate: build-dirs
	@docker run                                                            \
	    --rm                                                               \
	    --sig-proxy=true                                                   \
	    -u "$$(id -u):$$(id -g)"                                           \
	    -e HOME=/tmp                                                       \
	    -e GOPATH=/go                                                      \
	    -e GOCACHE=/.cache/go-build                                        \
	    -e GOTOOLCHAIN=local                                               \
	    -e GOFLAGS=-modcacherw                                             \
	    -v "$$(pwd -P)/.go:/go"                                            \
	    -v "$$(pwd -P):/go/src/$(PKG)"                                     \
	    -v "$$(pwd -P)/.go/cache:/.cache/go-build"                         \
	    -w /go/src/$(PKG)                                                  \
	    "$(BUILD_IMAGE)"                                                   \
	    ./hack/update-codegen.sh
# run linters, ensure generated code, etc.
.PHONY: verify
verify: build-dirs
	@set -e;                                                               \
	git_common_dir="$$(git rev-parse --git-common-dir)";                   \
	git_common_dir="$$(cd "$$git_common_dir" && pwd -P)";                  \
	set --;                                                                \
	if [ "$$git_common_dir" != "$$(pwd -P)/.git" ]; then                   \
	    set -- -v "$$git_common_dir:$$git_common_dir";                     \
	fi;                                                                    \
	# MTU is different in Docker in Docker than in Prow which can lead
	# random network issues. So we run in --network=host.
	# https://github.com/kubernetes/test-infra/issues/23741
	docker run                                                             \
	    --rm                                                               \
	    --sig-proxy=true                                                   \
		--network=host                                                     \
	    -u "$$(id -u):$$(id -g)"                                           \
	    -e HOME=/tmp                                                       \
	    -e GOCACHE=/.cache/go-build                                        \
	    -e GOTOOLCHAIN=local                                               \
	    -e GOFLAGS=-modcacherw                                             \
	    -e GIT_CONFIG_COUNT=1                                              \
	    -e GIT_CONFIG_KEY_0=safe.directory                                 \
	    -e GIT_CONFIG_VALUE_0='*'                                          \
	    -e PULL_BASE_REF                                                   \
	    -e PULL_PULL_SHA                                                   \
	    -e PULL_TITLE                                                      \
	    -v "$$(pwd -P)/.go:/go"                                            \
	    -v "$$(pwd -P):/src"                                               \
	    -v "$$(pwd -P)/.go/cache:/.cache/go-build"                         \
	    "$$@"                                                              \
	    -w /src                                                            \
	    "$(BUILD_IMAGE)"                                                   \
	    ./hack/verify-all.sh
