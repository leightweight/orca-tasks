# Builds the image from source, for development and trying changes on a
# cluster. Releases use Dockerfile.release, which copies goreleaser's binary.
ARG BASE_IMAGE=golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb
FROM ${BASE_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags '-s -w' -o orca-tasks ./cmd/orca-tasks

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=builder /workspace/orca-tasks /orca-tasks
# The attachment directory, owned by the nonroot user so a Docker volume mounted
# there starts out writable.
COPY --chown=65532:65532 .config/docker/data /data
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/orca-tasks"]
CMD ["serve"]
