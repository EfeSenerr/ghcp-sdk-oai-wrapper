FROM golang:1.26-alpine AS builder

ARG VERSION=dev

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -trimpath \
    -o /server ./cmd/server

# The Copilot CLI ships as a standalone native binary in a per-platform npm
# package; the `@github/copilot` package is only a Node launcher for it. Fetch
# the binary for the target platform (npm verifies the registry integrity
# hash) so the runtime image needs neither Node nor npm.
FROM --platform=$BUILDPLATFORM node:22-slim AS cli

# Pin @github/copilot to a known-compatible version. The Go SDK speaks a
# protocol version that must match the CLI; rebuilding the image later
# against a newer CLI could break compatibility silently. Bump intentionally
# alongside the github.com/github/copilot-sdk/go module version.
ARG COPILOT_CLI_VERSION=1.0.112
ARG TARGETARCH

WORKDIR /cli
RUN case "${TARGETARCH}" in \
        amd64) arch=x64 ;; \
        arm64) arch=arm64 ;; \
        *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && npm pack --silent "@github/copilot-linux-${arch}@${COPILOT_CLI_VERSION}" \
    && tar -xzf github-copilot-linux-*.tgz package/copilot \
    && install -m 0755 package/copilot /cli/copilot

# Runtime: Debian slim with a shell instead of upstream's distroless image.
# This fork enables the Copilot CLI's built-in agentic tools, and its shell
# tool needs bash (plus common utilities) inside the container. node:22-slim
# matches the previously deployed runtime, so tools that call node/npm keep
# working; git and wget are likewise available to the agent.
FROM node:22-slim

RUN apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends ca-certificates git wget \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

COPY --from=cli /cli/copilot /usr/local/bin/copilot
COPY --from=builder /server /server

# The image's node user is uid/gid 1000, matching the Helm chart's
# securityContext.runAsUser.
USER node
ENV HOME=/home/node \
    COPILOT_CLI_PATH=/usr/local/bin/copilot
WORKDIR /home/node
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/server", "--healthcheck"]

ENTRYPOINT ["/server"]
