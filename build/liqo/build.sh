#!/usr/bin/env bash

set -e
set -o nounset
set -o pipefail

usage() {
    echo "Usage: $0 [-m] [-p] <component-folder>"
    echo "  -p    Push the built image to the registry"
    echo "  -h    Show this help message"
}

if [ $# -ne 1 ]; then
    usage
    exit 1
fi

componentdir="$1"
if [ ! -d "$componentdir" ]; then
    echo "Error: $componentdir is not a directory" >&2
    exit 1
fi

component=$(basename "$componentdir")

# Set registry/org/tag if not already defined
DOCKER_REGISTRY="${DOCKER_REGISTRY:-us-docker.pkg.dev}"
DOCKER_ORGANIZATION="${DOCKER_ORGANIZATION:-castai-hub/library/liqo}"
DOCKER_TAG="${DOCKER_TAG:-latest}"
DOCKER_PUSH="${DOCKER_PUSH:-true}"
DOCKER_SIGN="${DOCKER_SIGN:-true}"
ARCHS="${ARCHS:-linux/amd64,linux/arm64}"

# Secondary registry: when both are set, the image is also tagged
# (and pushed) as ${GHCR_REGISTRY}/${GHCR_IMAGE_PREFIX}/<component>
GHCR_REGISTRY="${GHCR_REGISTRY:-}"
GHCR_IMAGE_PREFIX="${GHCR_IMAGE_PREFIX:-}"

echo "Downloading Go modules..."
start_time=$(date +%s)
go mod download
end_time=$(date +%s)
elapsed=$((end_time - start_time))
echo "Go modules downloaded in ${elapsed} seconds."

IFS=',' read -ra arch_array <<<"$ARCHS"
for arch in "${arch_array[@]}"; do
    arch_no_os=${arch#linux/} # Remove 'linux/' prefix
    os=$(echo "$arch" | cut -d'/' -f1)

    if [ "$os" != "linux" ]; then
        echo "Error: Only 'linux' OS is supported. Found: $os" >&2
        exit 1
    fi

    export GOOS="${os}"
    export GOARCH="${arch_no_os}"

    if [ "${arch_no_os}" == "arm/v7" ]; then
        export GOARM=7
        export GOARCH=arm
        arch_no_os="arm"
    fi

    mkdir -p "./bin/$arch_no_os"
    echo "Building $component for $arch..."
    if CGO_ENABLED=0 go build -ldflags="-s -w" -o "./bin/${arch_no_os}/${component}_${os}_${arch_no_os}" "$componentdir"; then
        echo "  Built $component for $arch."
    else
        echo "  Failed to build $component for $arch" >&2
    fi
done

if [[ "$component" == "geneve" || "$component" == "wireguard" ]]; then
    image_component="gateway/${component}"
else
    image_component="${component}"
fi

if [[ "$DOCKER_TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
    repo_suffix=""
else
    repo_suffix="-ci"
fi

image_tag="${DOCKER_REGISTRY}/${DOCKER_ORGANIZATION}/${image_component}${repo_suffix}:${DOCKER_TAG}"
tag_args=(-t "$image_tag")

if [ -n "$GHCR_REGISTRY" ] && [ -n "$GHCR_IMAGE_PREFIX" ]; then
    ghcr_tag="${GHCR_REGISTRY}/${GHCR_IMAGE_PREFIX}/${image_component}${repo_suffix}:${DOCKER_TAG}"
    tag_args+=(-t "$ghcr_tag")
    echo "Also tagging container image as $ghcr_tag"
fi

echo "Building container image $image_tag for architectures $ARCHS..."
docker buildx build --platform "${ARCHS}" \
    --build-arg COMPONENT="$component" \
    "${tag_args[@]}" -f ./build/liqo/Dockerfile . \
    "$(if $DOCKER_PUSH; then echo --push; else echo --load; fi)"

if $DOCKER_PUSH && $DOCKER_SIGN && command -v cosign >/dev/null; then
    digest=$(docker buildx imagetools inspect "$image_tag" --format '{{json .Manifest.Digest}}' | tr -d '"')
    for tag in "$image_tag" "${ghcr_tag:-}"; do
        [ -n "$tag" ] || continue
        ref="${tag%:*}@${digest}"
        echo "Signing container image $ref..."
        cosign sign --yes "$ref"
        cosign verify \
            --certificate-oidc-issuer https://token.actions.githubusercontent.com \
            --certificate-identity-regexp "${COSIGN_IDENTITY_REGEXP:-^https://github.com/castai/liqo/}" \
            "$ref" >/dev/null
        echo "Signed and verified $ref."
    done
fi
