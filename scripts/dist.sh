#!/usr/bin/env bash
# Builds the release archives into dist/: for every platform a standard build (fonts: wisp_fonts_medium) and a full
# build (wisp_fonts_full), each with the license notices of everything compiled in, plus SHA256SUMS.
#
# Usage: scripts/dist.sh VERSION        (PLATFORMS="linux/amd64 ..." narrows the platforms)
#
# File times come from SOURCE_DATE_EPOCH, else the last commit, so the same commit gives the same archives.
set -euo pipefail

version=${1:?usage: scripts/dist.sh VERSION}
[[ $version =~ ^[A-Za-z0-9._+-]+$ ]] || { echo "dist: bad version '$version'" >&2; exit 2; }
cd "$(git rev-parse --show-toplevel)"
commit=$(git rev-parse --short=12 HEAD)
epoch=${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct)}
platforms=${PLATFORMS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64}

rm -rf dist
mkdir -p dist/stage

# go_licenses writes the license files of the Go modules compiled into cmd/wisp for the current GOOS and GOARCH.
go_licenses() {
  go list -deps -tags "$1" -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/wisp |
    sort -u | while read -r path ver dir; do
      [[ $path == github.com/nmeilick/wisp/* ]] && continue
      for f in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE*; do
        [[ -f $f ]] || continue
        printf '==== %s %s: %s\n\n' "$path" "$ver" "${f##*/}"
        cat "$f"
        printf '\n'
      done
    done
}

for p in $platforms; do
  export GOOS=${p%/*} GOARCH=${p#*/} CGO_ENABLED=0
  for variant in standard full; do
    tags=wisp_fonts_medium suffix=
    [[ $variant == full ]] && tags=wisp_fonts_full suffix=-full
    name=wisp-$version-$GOOS-$GOARCH$suffix
    stage=dist/stage/$name
    exe=wisp
    [[ $GOOS == windows ]] && exe=wisp.exe
    echo "dist: $name"
    mkdir -p "$stage/licenses"
    go build -trimpath -tags "$tags" -ldflags "-s -w -buildid= -X main.version=$version -X main.commit=$commit" \
      -o "$stage/$exe" ./cmd/wisp
    cp LICENSE README.md "$stage/"
    cp -R render/fonts/assets/licenses "$stage/licenses/fonts"
    cp -R vt/third_party "$stage/licenses/terminal-engine"
    cp -R webui/third_party "$stage/licenses/web-dashboard"
    go_licenses "$tags" > "$stage/licenses/go-modules.txt"
    find "$stage" -exec touch -h -d "@$epoch" {} +
    if [[ $GOOS == windows ]]; then
      (cd dist/stage && find "$name" -print | LC_ALL=C sort | zip -qX -@ "../$name.zip")
    else
      tar --sort=name --mtime="@$epoch" --owner=0 --group=0 --numeric-owner -C dist/stage -cf - "$name" |
        gzip -9n > "dist/$name.tar.gz"
    fi
  done
done

rm -rf dist/stage
(cd dist && sha256sum wisp-* > SHA256SUMS)
echo "dist: wrote $(ls dist | wc -l) files to dist/"
