# Builds the image from source, for development and trying changes on a
# cluster. Releases use Dockerfile.release, which copies goreleaser's binary.
ARG BASE_IMAGE=golang:1.27@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666
FROM ${BASE_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags '-s -w' -o orca-tasks ./cmd/orca-tasks

FROM gcr.io/distroless/static:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931
COPY --from=builder /workspace/orca-tasks /orca-tasks
# The attachment directory, owned by the nonroot user so a Docker volume mounted
# there starts out writable.
COPY --chown=65532:65532 .config/docker/data /data
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/orca-tasks"]
CMD ["serve"]
