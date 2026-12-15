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

# Test for diffs, ignoring copyright year-only changes in generated headers
COPYRIGHT_YEAR_REGEX='^Copyright [0-9]{4} The Kubernetes Authors\.$'
diff_output=$(git diff -I"${COPYRIGHT_YEAR_REGEX}")
untracked_files=$(git ls-files --others --exclude-standard)
if [[ -n "${diff_output}" || -n "${untracked_files}" ]]; then
  if [[ -n "${untracked_files}" ]]; then
    echo "Untracked generated files:" >&2
    echo "${untracked_files}" >&2
  fi
  if [[ -n "${diff_output}" ]]; then
    git diff --name-status -I"${COPYRIGHT_YEAR_REGEX}" >&2
    echo "${diff_output}" >&2
  fi
  echo "Generated files need to be updated" >&2
  echo "Please run 'hack/update-codegen.sh'" >&2
  exit 1
fi

echo "Generated files are up to date"
echo
