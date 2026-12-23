#!/bin/bash

# Copyright 2017 The Kubernetes Authors.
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

# **NOTE** When adding new CRDs. Make sure to include the new rbac permissions in docs/deploy/resources/rbac.yaml

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
INGRESS_GCE_REPO_ROOT=$(cd "${SCRIPT_ROOT}/.." && pwd)

export GOBIN="${SCRIPT_ROOT}/tools/bin"
GOPATH="$(go env GOPATH)"
export GOPATH

echo "Using following variables for code generation:"
echo ""
echo "SCRIPT_ROOT=${SCRIPT_ROOT}"
echo "INGRESS_GCE_REPO_ROOT=${INGRESS_GCE_REPO_ROOT}"
echo "GOPATH=${GOPATH}"
echo ""

echo "Output files will be generated in appropriate paths inside ${GOPATH}/src"

echo ""
echo "Installing dependencies..."

# Go code dependencies tracked using https://github.com/golang/go/wiki/Modules#how-can-i-track-tool-dependencies-for-a-module
mkdir -p "${GOBIN}"
cd "${SCRIPT_ROOT}/tools"
go install "k8s.io/kube-openapi/cmd/openapi-gen" >/dev/null
OPENAPI_PKG="${GOBIN}"
go install "google.golang.org/protobuf/cmd/protoc-gen-go" >/dev/null
go install "google.golang.org/grpc/cmd/protoc-gen-go-grpc" >/dev/null

# protoc is not a Go binary, so download a pinned release. https://protobuf.dev/installation/
# The version is recorded in the headers of generated *.pb.go files.
PROTOC_VERSION="36.2"
case "$(uname -s)" in
  Linux) PROTOC_OS="linux" ;;
  Darwin) PROTOC_OS="osx" ;;
  *) echo "Unsupported OS for protoc: $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) PROTOC_ARCH="x86_64" ;;
  aarch64 | arm64) PROTOC_ARCH="aarch_64" ;;
  *) echo "Unsupported architecture for protoc: $(uname -m)" >&2; exit 1 ;;
esac
PROTOC_DIR="${GOBIN}/protoc-${PROTOC_VERSION}"
PROTOC="${PROTOC_DIR}/bin/protoc"
if [[ ! -x "${PROTOC}" ]]; then
  PROTOC_ZIP="protoc-${PROTOC_VERSION}-${PROTOC_OS}-${PROTOC_ARCH}.zip"
  curl -fsSL -o "${GOBIN}/${PROTOC_ZIP}" \
    "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/${PROTOC_ZIP}"
  rm -rf "${PROTOC_DIR}"
  go run "${SCRIPT_ROOT}/unzip/main.go" "${GOBIN}/${PROTOC_ZIP}" "${PROTOC_DIR}"
  rm -f "${GOBIN}/${PROTOC_ZIP}"
fi

# Non-Go code dependencies (like shell scripts) need to be handled separately.
cd "${GOBIN}"
rm -rf code-generator
git clone https://github.com/kubernetes/code-generator --quiet
cd code-generator
git checkout 9c63990c847dce9e6dca44ad39f7cc4e547bd55f --quiet # https://github.com/kubernetes/code-generator/releases/tag/v0.22.17
CODEGEN_PKG="${PWD}"

echo "Dependencies installed."

echo "Generating composite types"
cd "${INGRESS_GCE_REPO_ROOT}"
go run "pkg/composite/gen/main.go"

echo "Performing code generation for BackendConfig CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/backendconfig/client k8s.io/ingress-gce/pkg/apis \
  "backendconfig:v1beta1 backendconfig:v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for BackendConfig v1beta1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/backendconfig/v1beta1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/backendconfig/v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/backendconfig/v1beta1

echo "Generating openapi for BackendConfig v1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/backendconfig/v1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/backendconfig/v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/backendconfig/v1

echo "Performing code generation for FrontendConfig CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/frontendconfig/client k8s.io/ingress-gce/pkg/apis \
  "frontendconfig:v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for FrontendConfig v1beta1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/frontendconfig/v1beta1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/frontendconfig/v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/frontendconfig/v1beta1

echo "Performing code generation for ServiceNetworkEndpointGroup CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/svcneg/client k8s.io/ingress-gce/pkg/apis \
  "svcneg:v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for ServiceNetworkEndpointGroup v1beta1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1

echo "Performing code generation for ProviderConfig CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/providerconfig/client k8s.io/ingress-gce/pkg/apis \
  "providerconfig:v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for ProviderConfig v1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/providerconfig/v1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/providerconfig/v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/providerconfig/v1

echo "Performing code generation for ServiceAttachment CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/serviceattachment/client k8s.io/ingress-gce/pkg/apis \
  "serviceattachment:v1beta1,v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for ServiceAttachment v1beta1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/serviceattachment/v1beta1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/serviceattachment/v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/serviceattachment/v1beta1

echo "Generating openapi for ServiceAttachment v1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/serviceattachment/v1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/serviceattachment/v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/serviceattachment/v1


echo "Performing code generation for L4LBConfig CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/l4lbconfig/client k8s.io/ingress-gce/pkg/apis \
  "l4lbconfig:v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for L4LBConfig v1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/l4lbconfig/v1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/l4lbconfig/v1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/l4lbconfig/v1

  echo "Performing code generation for NetworkEndpointGroupBinding CRD"
"${CODEGEN_PKG}"/generate-groups.sh \
  "deepcopy,client,informer,lister" \
  k8s.io/ingress-gce/pkg/negbinding/client k8s.io/ingress-gce/pkg/apis \
  "negbinding:v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt

echo "Generating openapi for NetworkEndpointGroupBinding v1beta1"
"${OPENAPI_PKG}"/openapi-gen \
  --output-file zz_generated.openapi.go \
  --output-pkg k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1 \
  --output-dir "${GOPATH}/src/k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1" \
  --go-header-file "${SCRIPT_ROOT}"/boilerplate.go.txt \
  k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1

echo "Generating Go code for experiments proto"
cd "${INGRESS_GCE_REPO_ROOT}"
"${PROTOC}" \
  -I pkg/experiments/pb \
  --plugin=protoc-gen-go="${GOBIN}/protoc-gen-go" \
  --plugin=protoc-gen-go-grpc="${GOBIN}/protoc-gen-go-grpc" \
  --go_out=. --go_opt=module=k8s.io/ingress-gce \
  --go-grpc_out=. --go-grpc_opt=module=k8s.io/ingress-gce \
  pkg/experiments/pb/experiments.proto