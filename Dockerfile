#   Copyright The containerd Authors.

#   Licensed under the Apache License, Version 2.0 (the "License");
#   you may not use this file except in compliance with the License.
#   You may obtain a copy of the License at

#       http://www.apache.org/licenses/LICENSE-2.0

#   Unless required by applicable law or agreed to in writing, software
#   distributed under the License is distributed on an "AS IS" BASIS,
#   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#   See the License for the specific language governing permissions and
#   limitations under the License.

# -----------------------------------------------------------------------------
# syntax=docker/dockerfile:1

# Build the Linux kernel, erofs rootfs, and containerd shim for running nerdbox

ARG XX_VERSION=1.9.0
ARG GO_VERSION=1.26.3
ARG BASE_DEBIAN_DISTRO="bookworm"
ARG GOLANG_IMAGE="golang:${GO_VERSION}-${BASE_DEBIAN_DISTRO}"
ARG GOLANGCI_LINT_VERSION=2.7.2
ARG GOLANGCI_FROM_SOURCE=false
ARG DOCKER_VERSION=28.4.0
ARG DOCKER_IMAGE="docker:${DOCKER_VERSION}-cli"
ARG RUST_IMAGE="rust:1.89.0-slim-${BASE_DEBIAN_DISTRO}"

# xx is a helper for cross-compilation
FROM --platform=$BUILDPLATFORM tonistiigi/xx:${XX_VERSION} AS xx

FROM --platform=$BUILDPLATFORM ${GOLANG_IMAGE} AS base

RUN echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache
RUN apt-get update && apt-get install --no-install-recommends -y file

FROM base AS kernel-build-base

# Set environment variables for non-interactive installations
ENV DEBIAN_FRONTEND=noninteractive

RUN echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

# Install build dependencies
RUN --mount=type=cache,sharing=locked,id=kernel-aptlib,target=/var/lib/apt \
    --mount=type=cache,sharing=locked,id=kernel-aptcache,target=/var/cache/apt \
        apt-get update && apt-get install -y build-essential libncurses-dev flex bison libssl-dev libelf-dev bc cpio git wget xz-utils pahole

ARG KERNEL_VERSION="6.12.44"
ARG KERNEL_ARCH="x86_64"
ARG KERNEL_NPROC
ARG KERNEL_PAGE_SIZE="4k"

# Validate KERNEL_PAGE_SIZE early
RUN <<EOT
    set -e
    case "${KERNEL_PAGE_SIZE}" in
        4k|16k) ;;
        *) echo "ERROR: unsupported KERNEL_PAGE_SIZE=${KERNEL_PAGE_SIZE} (must be 4k or 16k)" ; exit 1 ;;
    esac
    if [ "${KERNEL_PAGE_SIZE}" = "16k" ] && [ "${KERNEL_ARCH}" != "arm64" ]; then
        echo "ERROR: KERNEL_PAGE_SIZE=16k is only supported on arm64, not ${KERNEL_ARCH}" ; exit 1
    fi
EOT

# Install cross-compiler if host architecture differs from target
RUN  --mount=type=cache,sharing=locked,id=kernel-aptlib,target=/var/lib/apt \
    --mount=type=cache,sharing=locked,id=kernel-aptcache,target=/var/cache/apt <<EOT
    HOST_ARCH=$(uname -m)
    # Normalize host arch to match KERNEL_ARCH naming
    case "${HOST_ARCH}" in
        aarch64) HOST_ARCH=arm64 ;;
    esac
    if [ "${HOST_ARCH}" != "${KERNEL_ARCH}" ]; then
        case "${KERNEL_ARCH}" in
            arm64) apt-get update && apt-get install -y gcc-aarch64-linux-gnu ;;
            x86_64) apt-get update && apt-get install -y gcc-x86-64-linux-gnu ;;
            *) echo "Unsupported architecture: ${KERNEL_ARCH}" ; exit 1 ;;
        esac
    fi
EOT

# Set the working directory
WORKDIR /usr/src

RUN wget https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-${KERNEL_VERSION}.tar.xz && \
    tar -xf linux-${KERNEL_VERSION}.tar.xz && \
    rm linux-${KERNEL_VERSION}.tar.xz && \
    mv linux-${KERNEL_VERSION} linux

#COPY --from=config-build /usr/src/fragments/.config /usr/src/linux/.config
COPY kernel/config-${KERNEL_VERSION}-${KERNEL_ARCH} /usr/src/linux/.config

COPY kernel/patches /usr/src/linux/patches
RUN <<EOT
    set -e
    for patch in $(ls -d /usr/src/linux/patches/*.patch); do
        patch -p1 -d /usr/src/linux --fuzz=0 < "$patch";
    done
EOT

# Adjust kernel page size for arm64 (x86_64 only supports 4k pages)
RUN <<EOT
    set -e
    if [ "${KERNEL_ARCH}" = "arm64" ] && [ "${KERNEL_PAGE_SIZE}" = "16k" ]; then
        /usr/src/linux/scripts/config --file /usr/src/linux/.config \
            --disable CONFIG_ARM64_4K_PAGES \
            --enable CONFIG_ARM64_16K_PAGES \
            --disable CONFIG_ARM64_64K_PAGES

        HOST_ARCH=$(uname -m)
        case "${HOST_ARCH}" in
            aarch64) HOST_ARCH=arm64 ;;
        esac
        CROSS_COMPILE=""
        if [ "${HOST_ARCH}" != "${KERNEL_ARCH}" ]; then
            case "${KERNEL_ARCH}" in
                arm64) CROSS_COMPILE=aarch64-linux-gnu- ;;
                x86_64) CROSS_COMPILE=x86_64-linux-gnu- ;;
            esac
        fi
        cd linux && ARCH="${KERNEL_ARCH}" CROSS_COMPILE="${CROSS_COMPILE}" make olddefconfig
    fi
EOT

# Build the kernel
# Seperate from base to allow config construction from fragments in the future
FROM kernel-build-base AS kernel-build

# Compile the kernel
RUN <<EOT
    set -e
    HOST_ARCH=$(uname -m)
    # Normalize host arch to match KERNEL_ARCH naming
    case "${HOST_ARCH}" in
        aarch64) HOST_ARCH=arm64 ;;
    esac
    CROSS_COMPILE=""
    if [ "${HOST_ARCH}" != "${KERNEL_ARCH}" ]; then
        case "${KERNEL_ARCH}" in
            arm64) CROSS_COMPILE=aarch64-linux-gnu- ;;
            x86_64) CROSS_COMPILE=x86_64-linux-gnu- ;;
        esac
    fi
    cd linux && ARCH="${KERNEL_ARCH}" CROSS_COMPILE="${CROSS_COMPILE}" make -j${KERNEL_NPROC:-$(nproc)}
EOT

RUN <<EOT
    set -e
    cd linux
    mkdir /build
    case "${KERNEL_ARCH}" in
        x86_64) cp vmlinux /build/kernel ;;
        arm64) cp arch/arm64/boot/Image /build/kernel ;;
        *) echo "Unsupported architecture: ${KERNEL_ARCH} " ; exit 1 ;;
    esac
EOT

FROM base AS shim-build

WORKDIR /go/src/github.com/containerd/nerdbox

ARG GO_DEBUG_GCFLAGS
ARG GO_GCFLAGS
ARG GO_BUILD_FLAGS
ARG GO_LDFLAGS
ARG TARGETOS
ARG TARGETARCH
ARG TARGETPLATFORM
ARG GOPROXY

RUN --mount=type=bind,target=.,rw \
    --mount=type=cache,target=/root/.cache/go-build,id=shim-build-$TARGETPLATFORM \
    GOOS=${TARGETOS} GOPROXY=${GOPROXY} GOARCH=${TARGETARCH} go build ${GO_DEBUG_GCFLAGS} ${GO_GCFLAGS} ${GO_BUILD_FLAGS} -o /build/containerd-shim-nerdbox-v1 ${GO_LDFLAGS} -tags 'no_grpc' ./cmd/containerd-shim-nerdbox-v1

FROM base AS vminit-build

WORKDIR /go/src/github.com/containerd/nerdbox

ARG GO_DEBUG_GCFLAGS
ARG GO_GCFLAGS
ARG GO_BUILD_FLAGS
ARG TARGETPLATFORM
ARG TARGETARCH
ARG GOPROXY

RUN --mount=type=bind,target=.,rw \
    --mount=type=cache,target=/root/.cache/go-build,id=vminit-build-$TARGETPLATFORM \
    GOARCH=${TARGETARCH} GOPROXY=${GOPROXY} go build ${GO_DEBUG_GCFLAGS} ${GO_GCFLAGS} ${GO_BUILD_FLAGS} -o /build/vminitd -ldflags '-extldflags \"-static\" -s -w' -tags 'osusergo netgo static_build no_grpc'  ./cmd/vminitd

# TODO: Use nix instructions to build crun statically
#FROM base AS crun-src
#
#ARG CRUN_VERSION=1.24
#
#WORKDIR /usr/src/crun
#RUN git init . && git remote add origin "https://github.com/containers/crun.git"
#
#RUN git fetch -q --depth 1 origin "${CRUN_VERSION}" +refs/tags/*:refs/tags/* && git checkout -q FETCH_HEAD
#
#FROM base AS crun-build
#WORKDIR /go/src/github.com/containers/crun
#ARG TARGETPLATFORM
#RUN --mount=type=cache,sharing=locked,id=crun-aptlib,target=/var/lib/apt \
#    --mount=type=cache,sharing=locked,id=crun-aptcache,target=/var/cache/apt \
#        apt-get update && apt-get install -y --no-install-recommends \
#            make git gcc build-essential pkgconf libtool \
#            libsystemd-dev libprotobuf-c-dev libcap-dev libseccomp-dev libyajl-dev \
#            go-md2man autoconf python3 automake
#RUN --mount=from=crun-src,src=/usr/src/crun,rw \
#    --mount=type=cache,target=/root/.cache/go-build,id=crun-build-$TARGETPLATFORM <<EOT
#  set -e
#  ./autogen.sh
#  ./configure
#  make
#  mkdir /build
#  mv crun /build/
#EOT

FROM base AS crun-build
WORKDIR /usr/src/crun

ARG TARGETARCH
RUN mkdir /build && wget -O /build/crun https://github.com/containers/crun/releases/download/1.24/crun-1.24-linux-${TARGETARCH}-disable-systemd

# Anchor process for guest PID namespaces (see crates/pause). Built against
# musl so it is fully static: it runs as PID 1 of a namespace in a rootfs that
# carries no dynamic loader of its own.
FROM "${RUST_IMAGE}" AS pause-build
WORKDIR /usr/src/pause

ARG TARGETARCH
RUN <<EOT
    set -e
    case "${TARGETARCH}" in
        amd64) triple=x86_64-unknown-linux-musl ;;
        arm64) triple=aarch64-unknown-linux-musl ;;
        *) echo "unsupported TARGETARCH for pause: ${TARGETARCH}" >&2; exit 1 ;;
    esac
    echo "${triple}" > /rust-target
    rustup target add "${triple}"
EOT

COPY crates/pause/ .
RUN --mount=type=cache,target=/usr/local/cargo/registry,id=pause-cargo-registry \
    --mount=type=cache,target=/usr/src/pause/target,id=pause-build-${TARGETARCH} <<EOT
    set -e
    triple="$(cat /rust-target)"
    cargo build --release --locked --target "${triple}"
    mkdir -p /build
    cp "target/${triple}/release/nerdbox-pause" /build/nerdbox-pause
EOT

FROM base AS erofs-build
WORKDIR /usr/src/rootfs
ARG TARGETPLATFORM
RUN --mount=type=cache,sharing=locked,id=erofs-aptlib,target=/var/lib/apt \
    --mount=type=cache,sharing=locked,id=erofs-aptcache,target=/var/cache/apt \
        apt-get update && apt-get install -y --no-install-recommends erofs-utils

# Create all mount-point directories required by vminitd's systemMounts.
# /etc is included so that a tmpfs can be mounted over it at runtime,
# making it writable even though the erofs image itself is read-only.
# /var/run is a symlink to /run so that crun state writes land on the
# writable /run tmpfs rather than failing against the read-only rootfs.
# Note: /run/containers (the sandbox shared filesystem mount point) is
# created at runtime under the /run tmpfs, so it does not need to be
# pre-created here.
RUN mkdir -p dev etc proc run sbin sys tmp var && ln -s /run var/run

COPY --from=vminit-build /build/vminitd ./sbin/vminitd
COPY --from=crun-build /build/crun ./sbin/crun
COPY --from=pause-build /build/nerdbox-pause ./sbin/nerdbox-pause

RUN <<EOT
    set -e
    chmod +x sbin/vminitd sbin/crun sbin/nerdbox-pause
    mkdir /build
    mkfs.erofs -zlz4 /build/nerdbox-rootfs.erofs .
EOT

FROM scratch AS kernel
ARG KERNEL_ARCH="x86_64"
COPY --from=kernel-build /build/kernel /nerdbox-kernel-${KERNEL_ARCH}

FROM scratch AS erofs
COPY --from=erofs-build /build/nerdbox-rootfs.erofs /nerdbox-rootfs.erofs

FROM scratch AS shim
COPY --from=shim-build /build/containerd-shim-nerdbox-v1 /containerd-shim-nerdbox-v1

FROM "${DOCKER_IMAGE}" AS docker-cli

FROM "${GOLANG_IMAGE}" AS dlv
RUN go install github.com/go-delve/delve/cmd/dlv@latest

FROM "${RUST_IMAGE}" AS libkrun-build
ARG LIBKRUN_VERSION=v1.19.0
ARG KERNEL_ARCH="x86_64"
# Pin to the commit that fixes get_extent_at binary search at extent
# boundaries (merged into imago main as 1907e11b).  A [patch.crates-io]
# git override substitutes by crate name regardless of version, so this
# replaces the 0.2.1 locked by libkrun's Cargo.lock without any sed patching.
ARG IMAGO_FIX_REV=1907e11b2e1420bd3a6aec1d697a2301c6916f74

RUN --mount=type=cache,sharing=locked,id=libkrun-aptlib,target=/var/lib/apt \
    --mount=type=cache,sharing=locked,id=libkrun-aptcache,target=/var/cache/apt \
        apt-get update && apt-get install -y git libcap-ng-dev libclang-19-dev llvm make

COPY script/patches/ /patches/
RUN git clone --depth 1 --branch ${LIBKRUN_VERSION} https://github.com/containers/libkrun.git && \
    cd libkrun && \
    git apply /patches/libkrun-*.patch && \
    printf '\n[patch.crates-io]\nimago = { git = "https://gitlab.com/hreitz/imago.git", rev = "%s" }\n' \
        "${IMAGO_FIX_REV}" >> Cargo.toml && \
    cargo update imago && \
    # Give the nerdbox build its own SONAME so that installing it into an
    # ldconfig-managed directory does not claim the stock libkrun.so.<major>.
    sed -i 's/-soname,libkrun\.so\./-soname,libkrun-nerdbox.so./' src/libkrun/build.rs && \
    make -j$(nproc) BLK=1 NET=1 && \
    readelf -d target/release/libkrun.so | grep -q 'SONAME.*\[libkrun-nerdbox\.so\.' && \
    cp /libkrun/target/release/libkrun.so /libkrun/target/release/libkrun-nerdbox-${KERNEL_ARCH}.so

FROM scratch AS libkrun
ARG KERNEL_ARCH="x86_64"
COPY --from=libkrun-build /libkrun/target/release/libkrun-nerdbox-${KERNEL_ARCH}.so /libkrun-nerdbox-${KERNEL_ARCH}.so

FROM ${GOLANG_IMAGE} AS dev
ARG CONTAINERD_VERSION=2.1.4
ARG TARGETARCH
ARG KERNEL_ARCH="x86_64"

ENV PATH=/go/src/github.com/containerd/nerdbox/_output:$PATH
WORKDIR /go/src/github.com/containerd/nerdbox

RUN --mount=type=cache,sharing=locked,id=dev-aptlib,target=/var/lib/apt \
    --mount=type=cache,sharing=locked,id=dev-aptcache,target=/var/cache/apt \
        apt-get update && apt-get install -y erofs-utils git make wget

RUN wget https://github.com/containerd/containerd/releases/download/v${CONTAINERD_VERSION}/containerd-${CONTAINERD_VERSION}-linux-${TARGETARCH}.tar.gz && \
    tar -C /usr/local/bin --strip-components=1 -xf containerd-${CONTAINERD_VERSION}-linux-${TARGETARCH}.tar.gz && \
    rm containerd-${CONTAINERD_VERSION}-linux-${TARGETARCH}.tar.gz

COPY --from=docker-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker-cli /usr/local/libexec/docker/cli-plugins/docker-buildx /usr/local/libexec/docker/cli-plugins/docker-buildx

COPY --from=dlv /go/bin/dlv /usr/local/bin/dlv

COPY --from=libkrun /libkrun-nerdbox-${KERNEL_ARCH}.so /usr/local/lib64/libkrun-nerdbox-${KERNEL_ARCH}.so
RUN ln -s libkrun-nerdbox-${KERNEL_ARCH}.so /usr/local/lib64/libkrun-nerdbox.so && \
    ln -s libkrun-nerdbox-${KERNEL_ARCH}.so /usr/local/lib64/libkrun.so
ENV LIBKRUN_PATH=/go/src/github.com/containerd/nerdbox/_output

VOLUME /var/lib/containerd


FROM base AS golangci-build
WORKDIR /src
ARG GOLANGCI_LINT_VERSION
ADD https://github.com/golangci/golangci-lint.git#v${GOLANGCI_LINT_VERSION} .
COPY --link --from=xx / /
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/ \
  xx-go --wrap && \
  go mod download
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/ \
  xx-go --wrap && \
  mkdir -p out && \
  go build -o /out/golangci-lint ./cmd/golangci-lint

FROM scratch AS golangci-binary-false
FROM scratch AS golangci-binary-true
COPY --from=golangci-build /out/golangci-lint golangci-lint
FROM golangci-binary-${GOLANGCI_FROM_SOURCE} AS golangci-binary

FROM base AS lint-base
ENV GOFLAGS="-buildvcs=false"
RUN <<EOT
apt-get update
apt-get install -y --no-install-recommends gcc libc6-dev yamllint
rm -rf /var/lib/apt/lists/*
EOT
ARG GOLANGCI_LINT_VERSION
ARG GOLANGCI_FROM_SOURCE
COPY --link --from=golangci-binary / /usr/bin/
RUN [ "${GOLANGCI_FROM_SOURCE}" = "true" ] && exit 0; wget -O- -nv https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s v${GOLANGCI_LINT_VERSION}
COPY --link --from=xx / /
WORKDIR /go/src/github.com/containerd/nerdbox

FROM lint-base AS golangci-lint
ARG TARGETNAME
ARG TARGETPLATFORM
RUN --mount=target=/go/src/github.com/containerd/nerdbox \
    --mount=target=/root/.cache,type=cache,id=lint-cache-${TARGETNAME}-${TARGETPLATFORM} \
  xx-go --wrap && \
  golangci-lint run -c .golangci.yml && \
  touch /golangci-lint.done

FROM lint-base AS golangci-verify-false
RUN --mount=target=/go/src/github.com/containerd/nerdbox \
  golangci-lint config verify && \
  touch /golangci-verify.done

FROM scratch AS golangci-verify-true
COPY <<EOF /golangci-verify.done
EOF

FROM golangci-verify-${GOLANGCI_FROM_SOURCE} AS golangci-verify

FROM lint-base AS yamllint
RUN --mount=target=/go/src/github.com/containerd/nerdbox \
  yamllint -c .yamllint.yml --strict . && \
  touch /yamllint.done

FROM scratch AS lint
COPY --link --from=golangci-lint /golangci-lint.done /
COPY --link --from=golangci-verify /golangci-verify.done /
COPY --link --from=yamllint /yamllint.done /
