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

set -o errexit
set -o nounset
set -o pipefail

SCRIPT_ROOT=$(dirname "${BASH_SOURCE}")/..
_tmp="$(mktemp -d -t "ingress-gce.XXXXXX")"
_gopath="$(mktemp -d -t "ingress-gce-gopath.XXXXXX")"

cleanup() {
 git worktree remove -f "${_tmp}" || true
 rm -rf "${_tmp}" "${_gopath}"
}

trap cleanup EXIT
trap 'exit 130' SIGINT

git worktree add -f -q "${_tmp}" HEAD
mkdir -p "${_gopath}/src/k8s.io"
ln -s "${_tmp}" "${_gopath}/src/k8s.io/ingress-gce"
cd "${_tmp}"

# Update generated code inside the temporary worktree rather than any host GOPATH checkout.
GOMODCACHE="$(go env GOMODCACHE)" GOPATH="${_gopath}" hack/update-codegen.sh

# Test for diffs, ignoring copyright year-only changes in generated headers.
COPYRIGHT_YEAR_REGEX='^Copyright [0-9]{4} The Kubernetes Authors\.$'
# As well as protoc, protoc-gen-go, or protoc-gen-go-grpc version-only changes in generated *.pb.go headers.
# Other changes inside .pb.go that are not version will trigger a need to rerun update-codegen.
PROTOC_VERSION_REGEX='^// ([[:blank:]]+|- )protoc(-gen-go(-grpc)?)?[[:blank:]]+v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z._+-]+)?$'

non_pb_diff=$(git diff -I"${COPYRIGHT_YEAR_REGEX}" -- . ':(exclude)*.pb.go')
pb_diff=$(git diff -I"${COPYRIGHT_YEAR_REGEX}" -I"${PROTOC_VERSION_REGEX}" -- '*.pb.go')
untracked_files=$(git ls-files --others --exclude-standard)
if [[ -n "${non_pb_diff}" || -n "${pb_diff}" || -n "${untracked_files}" ]]; then
  if [[ -n "${untracked_files}" ]]; then
    echo "Untracked generated files:" >&2
    echo "${untracked_files}" >&2
  fi
  if [[ -n "${non_pb_diff}" ]]; then
    echo "${non_pb_diff}" >&2
  fi
  if [[ -n "${pb_diff}" ]]; then
    echo "${pb_diff}" >&2
  fi
  echo "Generated files need to be updated" >&2
  echo "Please run 'make generate'" >&2
  exit 1
fi

echo "Generated files are up to date"
echo
