#!/usr/bin/env bash
# Builds the bundled helpers for Copilot Model Bridge.app into macos/build/helpers:
#   ghcp-server  the Go proxy (darwin/arm64)
#   copilot      GitHub's Developer ID-signed Copilot CLI native binary
# The CLI version is shared with the Docker image (ARG COPILOT_CLI_VERSION).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
OUT="${ROOT}/macos/build/helpers"
VERSION="${VERSION:-dev}"
CLI_VERSION="${COPILOT_CLI_VERSION:-$(sed -n 's/^ARG COPILOT_CLI_VERSION=//p' "${ROOT}/Dockerfile")}"
GITHUB_TEAM_ID="VEKTX9H2N7"

[ -n "${CLI_VERSION}" ] || { echo "cannot determine COPILOT_CLI_VERSION" >&2; exit 1; }
mkdir -p "${OUT}"

echo "==> Building ghcp-server ${VERSION} (darwin/arm64)"
(cd "${ROOT}" && CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 \
  go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o "${OUT}/ghcp-server" ./cmd/server)

echo "==> Fetching @github/copilot-darwin-arm64@${CLI_VERSION}"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
(cd "${TMP}" && npm pack --silent "@github/copilot-darwin-arm64@${CLI_VERSION}" >/dev/null)
tar -xzf "${TMP}"/github-copilot-darwin-arm64-*.tgz -C "${TMP}" package/copilot
install -m 0755 "${TMP}/package/copilot" "${OUT}/copilot"

echo "==> Verifying the Copilot CLI signature"
codesign --verify --strict --verbose=1 "${OUT}/copilot"
TEAM="$(codesign -dv "${OUT}/copilot" 2>&1 | sed -n 's/^TeamIdentifier=//p')"
if [ "${TEAM}" != "${GITHUB_TEAM_ID}" ]; then
  echo "unexpected Copilot CLI signer team '${TEAM}' (want ${GITHUB_TEAM_ID})" >&2
  exit 1
fi
echo "==> Helpers ready in ${OUT}"
