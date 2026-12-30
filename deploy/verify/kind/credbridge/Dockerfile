# credbridge, the kind verification environment's stand-in for the EKS Pod
# Identity agent. Build from the repository
# root:
#
#   docker build -f deploy/verify/kind/credbridge/Dockerfile -t localhost:5001/statecairn-credbridge .
#
# The base images are the same, pinned by digest, as the statecairn images
# (Dockerfile, docs/about/dependencies.md). The result is a static Go binary on
# distroless static (nonroot, UID 65532).

FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY go.mod go.sum ./
COPY deploy/verify/kind/credbridge ./deploy/verify/kind/credbridge
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/credbridge ./deploy/verify/kind/credbridge

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/credbridge /credbridge
USER 65532:65532
ENTRYPOINT ["/credbridge"]
