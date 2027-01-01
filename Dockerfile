# Harbormaster image: web build -> Go build -> distroless nonroot runtime.
# Build: make image VERSION=<version> [ARCH=amd64|arm64]  (default amd64, matching the module's cpu_architecture=X86_64)
# The web and Go stages run on the build host's native platform and cross-compile, so building for
# another architecture needs no emulation; only the final distroless stage is for the target platform.

# node:26.15.1-alpine3.25
FROM --platform=$BUILDPLATFORM node:26.15.1-alpine3.25@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS web-build
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
# vite.config.ts writes to ../internal/web/dist, i.e. /src/internal/web/dist
RUN npm run build

# golang:1.27.5-alpine3.25
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS go-build
ARG VERSION=dev
ARG COMMIT=none
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
# Replace the tracked placeholder with the real web build before embedding.
COPY --from=web-build /src/internal/web/dist ./internal/web/dist
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o /out/harbormaster ./cmd/harbormaster

# gcr.io/distroless/static-debian13:nonroot (no versioned tags; pinned by digest)
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=go-build /out/harbormaster /harbormaster
USER nonroot:nonroot
ENV HM_LISTEN=:8480
EXPOSE 8480
# Exec form: the image has no shell.
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD ["/harbormaster", "healthcheck"]
ENTRYPOINT ["/harbormaster"]
CMD ["serve"]
