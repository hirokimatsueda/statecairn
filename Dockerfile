# Images of statecairn:
#
#   docker build --target api    -t <registry>/statecairn-api .
#   docker build --target runner -t <registry>/statecairn-runner .
#
# For amd64 and arm64 nodes alike, publish one image (one digest) that
# holds both; the ValidatingAdmissionPolicy then admits the same digest
# on either kind of node:
#
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     --target runner -t <registry>/statecairn-runner --push .
#
# The build stages run on the builder's own platform (no emulation): Go
# cross-compiles for the target. The API image is the static Go binary on
# distroless static (nonroot, UID 65532): no shell, no package manager, CA
# certificates included.
#
# The runner image holds git, which terraform runs to install modules from
# Git sources, and so a shell, which git runs its credential helpers with.
# Its root file system is made of Alpine
# packages installed for the target architecture by apk, which checks
# their signatures with Alpine's keys for that architecture; the image has
# no apk. It runs as UID 65532. The runner image holds no terraform; the
# runner downloads the registered release for its platform and checks its
# SHA-256. On arm64 nodes, providers
# without a linux_arm64 build cannot be installed.
#
# The base images are pinned by digest, the runner's packages by version
# (docs/about/dependencies.md): a newer package in the repository fails the
# build until its version is updated here. Use the built images by digest
# too.

FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/statecairn-api ./cmd/statecairn-api \
 && GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/statecairn-runner ./cmd/statecairn-runner

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS api
COPY --from=build /out/statecairn-api /statecairn-api
USER 65532:65532
ENTRYPOINT ["/statecairn-api"]
CMD ["serve"]

# The runner's root file system, for TARGETARCH, from Alpine 3.25's main
# repository (supported until 2028-11-01). The packages' install scripts
# are not run (they are built for the target, which the builder may not
# execute). What busybox's would do, link its applets, is done here from
# the builder's busybox, which must be the same version: git runs some
# commands as shell scripts (git submodule, which terraform runs after a
# clone) that need sh, sed and the like. The repository keeps only the
# latest release of a package, so the builder's busybox is brought to the
# pinned one first (the image may still carry an older release). apk's log,
# which holds the time of the install, is removed so that rebuilding the
# same commit gives the same digest.
FROM --platform=$BUILDPLATFORM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS runner-rootfs
ARG TARGETARCH
RUN case "$TARGETARCH" in \
      amd64) arch=x86_64 ;; \
      arm64) arch=aarch64 ;; \
      *) echo "unsupported architecture $TARGETARCH" >&2; exit 1 ;; \
    esac \
 && apk add --no-cache busybox=1.38.0-r13 \
 && apk add --root /rootfs --arch "$arch" --initdb --no-cache --no-scripts \
      --keys-dir "/usr/share/apk/keys/$arch" --repositories-file /etc/apk/repositories \
      alpine-baselayout-data=3.8.0-r0 \
      busybox=1.38.0-r13 \
      ca-certificates-bundle=20261020-r0 \
      git=2.56.1-r0 \
 && test "$(apk list -I busybox 2>/dev/null | cut -d' ' -f1)" = busybox-1.38.0-r13 \
 && test "$(apk --root /rootfs list -I busybox 2>/dev/null | cut -d' ' -f1)" = busybox-1.38.0-r13 \
 && /bin/busybox --list-full | while read -r applet; do \
      [ -e "/rootfs/$applet" ] || [ -L "/rootfs/$applet" ] || ln -s /bin/busybox "/rootfs/$applet"; \
    done \
 && test -L /rootfs/bin/sh \
 && rm /rootfs/var/log/apk.log \
 && echo 'nonroot:x:65532:65532:nonroot:/home/nonroot:/sbin/nologin' >> /rootfs/etc/passwd \
 && echo 'nonroot:x:65532:' >> /rootfs/etc/group \
 && mkdir -p /rootfs/home/nonroot /rootfs/tmp \
 && chown 65532:65532 /rootfs/home/nonroot \
 && chmod 1777 /rootfs/tmp

FROM scratch AS runner
COPY --from=runner-rootfs /rootfs/ /
COPY --from=build /out/statecairn-runner /statecairn-runner
USER 65532:65532
ENTRYPOINT ["/statecairn-runner"]
