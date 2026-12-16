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

# Tags pushed container images (arch-specific repos, multiarch manifest, and
# per-arch child manifests referenced by the multiarch manifest) with a
# `public-image-` prefixed tag, while preserving a permanent
# `deprecated-public-image-<sha256>` tag on any previously tagged images.
#
# When an `EOL-branch` file exists in the repository root, the script instead
# deprecates both any previously tagged images and the newly pushed images
# immediately (`deprecated-public-image-<sha256>`), deletes existing
# `public-image-<version>*` tags, and adds `<version>-<arch>` branch tags to
# the multiarch repository's per-arch child manifests.
#
# Required ENV variables:
# * REGISTRY           (e.g. "gcr.io/k8s-ingress-image-push")
# * VERSION            (e.g. "release-1.35" or "main")
#
# Optional ENV variables:
# * CONTAINER_BINARIES    (default: "glbc 404-server-with-metrics echo")
# * ALL_ARCH              (default: "amd64 arm64")
# * CONTAINER_PREFIX      (default: "ingress-gce")
# * PUBLIC_TAG_PREFIX     (default: "public-image-")
# * DEPRECATED_TAG_PREFIX (default: "deprecated-public-image-")
# * REPO_ROOT             (default: repository root containing this script)
# * EOL_FILE              (default: "${REPO_ROOT}/EOL-branch")
# * KRANE                 (optional path to pre-installed krane binary)

set -o errexit
set -o nounset
set -o pipefail

REGISTRY="${REGISTRY:?REGISTRY must be set (e.g. gcr.io/k8s-ingress-image-push)}"
VERSION="${VERSION:?VERSION must be set (e.g. release-1.35)}"
CONTAINER_BINARIES="${CONTAINER_BINARIES:-glbc 404-server-with-metrics echo}"
ALL_ARCH="${ALL_ARCH:-amd64 arm64}"
CONTAINER_PREFIX="${CONTAINER_PREFIX:-ingress-gce}"
PUBLIC_TAG_PREFIX="${PUBLIC_TAG_PREFIX:-public-image-}"
DEPRECATED_TAG_PREFIX="${DEPRECATED_TAG_PREFIX:-deprecated-public-image-}"
REPO_ROOT="${REPO_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." &> /dev/null && pwd -P)}"
EOL_FILE="${EOL_FILE:-${REPO_ROOT}/EOL-branch}"

IS_EOL_BRANCH="false"
if [[ -e "${EOL_FILE}" ]]; then
  IS_EOL_BRANCH="true"
fi

TMP_DIR=""
KRANE="${KRANE:-}"

cleanup() {
  if [[ -n "${TMP_DIR}" && -d "${TMP_DIR}" ]]; then
    rm -rf "${TMP_DIR}"
  fi
}

download_krane() {
  local dest_dir="$1"
  local krane_version="v0.22.1"
  local os arch tarball download_url expected_sha256

  os="$(uname -s)"
  case "$(uname -m)" in
    x86_64|amd64) arch="x86_64" ;;
    aarch64|arm64) arch="arm64" ;;
    armv6l) arch="armv6" ;;
    i386|i686) arch="i386" ;;
    *) arch="$(uname -m)" ;;
  esac

  tarball="go-containerregistry_${os}_${arch}.tar.gz"
  download_url="https://github.com/google/go-containerregistry/releases/download/${krane_version}/${tarball}"

  # Pinned SHA-256 checksums for go-containerregistry v0.22.1 release archives
  local -A expected_sha256_map=(
    ["go-containerregistry_Linux_arm64.tar.gz"]="898c0cff975f898a33e8c4580bdafb0e7c02c7faa33374e946762f97c4ab7110"
    ["go-containerregistry_Linux_armv6.tar.gz"]="cf9fa6a9a651c280257bb5ad506b369c50b7860d1f829ca6c4035b320c2cafbb"
    ["go-containerregistry_Linux_i386.tar.gz"]="3af7f0228374fb57972ac4ada7fb8545400c8b50ceeb9d06ef59ce46997c9558"
    ["go-containerregistry_Linux_x86_64.tar.gz"]="0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0"
  )

  expected_sha256="${expected_sha256_map[${tarball}]:-}"
  if [[ -z "${expected_sha256}" ]]; then
    echo "Error: Unsupported platform ${os}_${arch} for krane download verification." >&2
    return 1
  fi

  echo "Downloading krane ${krane_version} (${tarball})..."
  curl -fsSL "${download_url}" -o "${dest_dir}/${tarball}"
  if command -v sha256sum >/dev/null 2>&1; then
    echo "${expected_sha256}  ${dest_dir}/${tarball}" | sha256sum -c -
  else
    echo "${expected_sha256}  ${dest_dir}/${tarball}" | shasum -a 256 -c -
  fi
  tar -xzf "${dest_dir}/${tarball}" -C "${dest_dir}" krane
  KRANE="${dest_dir}/krane"
}

validate_digest() {
  local digest="$1"
  if [[ ! "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "Error: Unexpected digest format: '${digest}'" >&2
    return 1
  fi
}

list_repo_tags() {
  local repo="$1"
  local out_file="$2"
  "${KRANE}" ls "${repo}" > "${out_file}"
}

tag_as_deprecated() {
  local repo="$1"
  local digest="$2"
  local reason="$3"

  validate_digest "${digest}"
  local deprecated_tag="${DEPRECATED_TAG_PREFIX}${digest#sha256:}"
  echo "Deprecating ${reason} (${digest}) as ${deprecated_tag}"
  "${KRANE}" tag "${repo}@${digest}" "${deprecated_tag}"
}

# Tags a digest with public_tag (normal branch), or deprecates it immediately
# and deletes any existing public_tag (EOL branch).
# If public_tag already exists in repo and points to a different digest, the
# previous digest is first tagged with deprecated-public-image-<sha256_hex> so
# it retains a permanent tag.
tag_digest_with_deprecation() {
  local repo="$1"
  local new_digest="$2"
  local public_tag="$3"
  local existing_tags_file="$4"

  validate_digest "${new_digest}"

  local has_public_tag="false"
  local old_digest=""
  if grep -Fxq -- "${public_tag}" "${existing_tags_file}"; then
    has_public_tag="true"
    old_digest=$("${KRANE}" digest "${repo}:${public_tag}")
    validate_digest "${old_digest}"
  fi

  if [[ "${IS_EOL_BRANCH}" == "true" ]]; then
    if [[ "${has_public_tag}" == "true" && "${old_digest}" != "${new_digest}" ]]; then
      tag_as_deprecated "${repo}" "${old_digest}" "previous ${repo}:${public_tag}"
    fi

    tag_as_deprecated "${repo}" "${new_digest}" "EOL image in ${repo}"

    if [[ "${has_public_tag}" == "true" ]]; then
      echo "Deleting ${repo}:${public_tag} on EOL branch"
      "${KRANE}" delete "${repo}:${public_tag}"
    fi
    return 0
  fi

  if [[ "${has_public_tag}" == "true" ]]; then
    if [[ "${old_digest}" == "${new_digest}" ]]; then
      echo "Skipping ${repo}:${public_tag}: already points to ${new_digest}"
      return 0
    fi
    tag_as_deprecated "${repo}" "${old_digest}" "previous ${repo}:${public_tag}"
  fi

  echo "Tagging ${repo}@${new_digest} as ${public_tag}"
  "${KRANE}" tag "${repo}@${new_digest}" "${public_tag}"
}

tag_binary_public_images() {
  local binary="$1"
  local multiarch_repo="${REGISTRY}/${CONTAINER_PREFIX}-${binary}"
  local public_tag="${PUBLIC_TAG_PREFIX}${VERSION}"
  local tags_file="${TMP_DIR}/tags.list"

  echo "=== Tagging public images for ${binary} (version: ${VERSION}) ==="

  # 1. Per-arch legacy repositories:
  #    <registry>/<prefix>-<binary>-<arch>:public-image-<version>
  local arch
  for arch in ${ALL_ARCH}; do
    local arch_repo="${multiarch_repo}-${arch}"
    local arch_digest
    arch_digest=$("${KRANE}" digest "${arch_repo}:${VERSION}")
    validate_digest "${arch_digest}"

    list_repo_tags "${arch_repo}" "${tags_file}"
    tag_digest_with_deprecation "${arch_repo}" "${arch_digest}" "${public_tag}" "${tags_file}"
  done

  # 2. Multiarch repository:
  #    <registry>/<prefix>-<binary>:public-image-<version>        (multiarch manifest)
  #    <registry>/<prefix>-<binary>:public-image-<version>-<arch> (referenced arch images)
  local multiarch_digest
  multiarch_digest=$("${KRANE}" digest "${multiarch_repo}:${VERSION}")
  validate_digest "${multiarch_digest}"

  list_repo_tags "${multiarch_repo}" "${tags_file}"
  tag_digest_with_deprecation "${multiarch_repo}" "${multiarch_digest}" "${public_tag}" "${tags_file}"

  for arch in ${ALL_ARCH}; do
    local child_digest
    child_digest=$("${KRANE}" digest --platform "linux/${arch}" "${multiarch_repo}@${multiarch_digest}")
    validate_digest "${child_digest}"
    if [[ "${child_digest}" == "${multiarch_digest}" ]]; then
      echo "Error: Resolved linux/${arch} digest matches multiarch manifest digest (${multiarch_digest}) for ${multiarch_repo}" >&2
      return 1
    fi
    tag_digest_with_deprecation "${multiarch_repo}" "${child_digest}" "${public_tag}-${arch}" "${tags_file}"
    if [[ "${IS_EOL_BRANCH}" == "true" ]]; then
      echo "Tagging ${multiarch_repo}@${child_digest} as ${VERSION}-${arch}"
      "${KRANE}" tag "${multiarch_repo}@${child_digest}" "${VERSION}-${arch}"
    fi
  done
}

main() {
  TMP_DIR="$(mktemp -d)"
  trap cleanup EXIT

  if [[ "${IS_EOL_BRANCH}" == "true" ]]; then
    echo "EOL marker file found (${EOL_FILE}): deprecating images immediately and removing ${PUBLIC_TAG_PREFIX}${VERSION}* tags"
  fi

  if [[ -z "${KRANE}" ]]; then
    download_krane "${TMP_DIR}"
  elif [[ ! -x "${KRANE}" ]]; then
    echo "Error: KRANE='${KRANE}' is not executable" >&2
    exit 1
  fi

  local binary
  for binary in ${CONTAINER_BINARIES}; do
    tag_binary_public_images "${binary}"
  done
}

main "$@"
