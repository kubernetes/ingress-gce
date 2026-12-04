#!/bin/bash
#
# Copyright 2026 The Kubernetes Authors.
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

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." &> /dev/null && pwd -P)"
cd "${REPO_ROOT}"

EOL_FILE="EOL-branch"

matches_eol_prefix() {
    local title="$1"
    if [[ -n "${PULL_BASE_REF:-}" ]]; then
        [[ "${title}" == "[${PULL_BASE_REF}-EOL]"* ]]
    else
        [[ "${title}" =~ ^\[[^][:space:]]+-EOL\] ]]
    fi
}

echo -n "Checking branch EOL status: "
if [[ -e "${EOL_FILE}" ]]; then
    # In Prow presubmits, HEAD is a synthetic merge commit; inspect PULL_PULL_SHA when available.
    COMMIT_SHA="${PULL_PULL_SHA:-HEAD}"
    COMMIT_TITLE="$(git log -1 --format=%s "${COMMIT_SHA}")"

    if matches_eol_prefix "${COMMIT_TITLE}"; then
        echo "PASS (EOL override matched commit title: ${COMMIT_TITLE})"
        echo
        exit 0
    fi

    if [[ -n "${PULL_TITLE:-}" ]] && matches_eol_prefix "${PULL_TITLE}"; then
        echo "PASS (EOL override matched PR title: ${PULL_TITLE})"
        echo
        exit 0
    fi

    EXPECTED_PREFIX="[${PULL_BASE_REF:-<branch>}-EOL]"
    echo "FAIL - this branch is End-Of-Life (found ${EOL_FILE}) and no longer accepts changes."
    echo "To intentionally modify an EOL branch, prefix the commit or PR title with '${EXPECTED_PREFIX}'."
    if [[ -f "${EOL_FILE}" && -s "${EOL_FILE}" ]]; then
        echo
        cat "${EOL_FILE}"
    fi
    echo
    exit 1
fi
echo "PASS"
echo
