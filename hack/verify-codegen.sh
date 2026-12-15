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

cleanup() {
 git worktree remove -f "${_tmp}"
}

trap "cleanup" EXIT SIGINT

git worktree add -f -q "${_tmp}" HEAD
cd "${_tmp}"

# Update generated code
hack/update-codegen.sh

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
