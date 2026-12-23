#!/usr/bin/env bash
# Build the release artifacts of the Git Backup plugin.
#
#   ./build.sh                build every supported platform, one package each
#   ./build.sh --host-only    build and package the current platform only
#   ./build.sh --prebuilt DIR package every platform from the executables in DIR
#
# Every platform gets its own package, dist/<id>-<version>-<goos>-<goarch>.tar.gz,
# holding one binary and a plugin.json whose server.executables names only that
# platform, as a per-platform package must, so no node downloads binaries it
# never runs. A <archive>.sha256 file sits next to each archive for the catalog.
#
# The release workflow compiles the platforms in parallel jobs and packages
# the executables with --prebuilt: DIR holds one per platform, named as in the
# package, git-backup-<goos>-<goarch> with .exe on Windows.
#
# The package layout matches what nginx-ui expects when it installs a plugin:
# plugin.json sits at the root of the archive, next to server/, locales/, pages/ and the
# documentation.
#
# The packages are unsigned. The release workflow signs them with the official
# plugin key through nginxui/plugin-release, which also writes plugin.sums. A
# local build installs on a host in developer mode, or after
# "nginx-ui plugin sign <package> --key <key>".
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DIST="${ROOT}/dist"
STAGE="${DIST}/stage"
BIN="${DIST}/bin"

PLUGIN_ID="com.nginxui.git-backup"
BIN_PREFIX="git-backup"

usage() {
  echo "usage: $0 [--host-only] [--prebuilt DIR]"
}

HOST_ONLY=0
PREBUILT=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --host-only) HOST_ONLY=1 ;;
    --prebuilt)
      if [[ $# -lt 2 || ! -d "$2" ]]; then
        usage >&2
        exit 2
      fi
      PREBUILT="$(cd "$2" && pwd)"
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      usage >&2
      exit 2
      ;;
  esac
  shift
done

cd "${ROOT}"

if [[ ! -f plugin.json ]]; then
  echo "plugin.json is missing" >&2
  exit 1
fi

# The version is read from the manifest so it has one source.
VERSION="$(sed -n 's/^  "version": "\(.*\)",$/\1/p' plugin.json | head -n 1)"
if [[ -z "${VERSION}" ]]; then
  echo "could not read the version from plugin.json" >&2
  exit 1
fi

# The platforms Nginx UI is released for. The host names a platform by GOOS
# and GOARCH only, so one linux-arm package serves ARMv5 to ARMv7: it is built
# for ARMv5, which the later ones run. MIPS keeps the hard float default, as
# Nginx UI does.
PLATFORMS=(
  "linux/amd64"
  "linux/arm64"
  "linux/386"
  "linux/arm"
  "linux/riscv64"
  "linux/loong64"
  "linux/mips"
  "linux/mipsle"
  "linux/mips64"
  "linux/mips64le"
  "darwin/amd64"
  "darwin/arm64"
  "windows/amd64"
  "windows/arm64"
  "windows/386"
)

if [[ "${HOST_ONLY}" -eq 1 ]]; then
  PLATFORMS=("$(go env GOOS)/$(go env GOARCH)")
fi

# Keep macOS tar from adding AppleDouble "._*" entries for extended attributes.
export COPYFILE_DISABLE=1

# sha256_hex prints the lowercase hex sha256 of one file. The file is read from
# stdin so its name cannot change the output.
sha256_hex() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum <"$1" | cut -d ' ' -f 1
  else
    shasum -a 256 <"$1" | cut -d ' ' -f 1
  fi
}

# sha256_line prints "<digest>  <file name>", the format sha256sum -c reads.
sha256_line() {
  local file="$1"
  printf '%s  %s\n' "$(sha256_hex "${file}")" "$(basename "${file}")"
}

# binary_name is the packaged file name of one platform's executable.
binary_name() {
  local goos="$1" goarch="$2"
  local name="${BIN_PREFIX}-${goos}-${goarch}"
  if [[ "${goos}" == "windows" ]]; then
    name="${name}.exe"
  fi
  echo "${name}"
}

# stage_common copies what every package ships besides the binaries.
stage_common() {
  local dir="$1"
  cp -R "${ROOT}/locales" "${ROOT}/pages" "${dir}/"
  for doc in README.md LICENSE; do
    if [[ -f "${ROOT}/${doc}" ]]; then
      cp "${ROOT}/${doc}" "${dir}/${doc}"
    fi
  done
}

# package_dir writes one archive with plugin.json as its first entry. The top level entries are listed explicitly
# so the archive has no "./" root entry.
package_dir() {
  local dir="$1" archive="$2"
  local entries=(plugin.json)
  for entry in README.md LICENSE locales pages server; do
    if [[ -e "${dir}/${entry}" ]]; then
      entries+=("${entry}")
    fi
  done
  rm -f "${archive}" "${archive}.sha256"
  tar -czf "${archive}" -C "${dir}" "${entries[@]}"
  sha256_line "${archive}" >"${archive}.sha256"
  OUTPUTS+=("${archive}" "${archive}.sha256")
}

rm -rf "${STAGE}" "${BIN}" "${DIST}/pkg"
rm -f "${DIST}/${PLUGIN_ID}-${VERSION}"*.tar.gz "${DIST}/${PLUGIN_ID}-${VERSION}"*.tar.gz.sha256
mkdir -p "${STAGE}" "${BIN}"

# The manifest tool narrows plugin.json to one platform per package.
MANIFEST_TOOL="${DIST}/.manifest-tool"
go build -o "${MANIFEST_TOOL}" ./cmd/manifest

echo "building ${PLUGIN_ID} ${VERSION}"

OUTPUTS=()
for platform in "${PLATFORMS[@]}"; do
  goos="${platform%%/*}"
  goarch="${platform##*/}"
  key="${goos}-${goarch}"
  name="$(binary_name "${goos}" "${goarch}")"

  echo "  ${goos}/${goarch}"
  if [[ -n "${PREBUILT}" ]]; then
    if [[ ! -f "${PREBUILT}/${name}" ]]; then
      echo "${PREBUILT}/${name} is missing" >&2
      exit 1
    fi
    cp "${PREBUILT}/${name}" "${BIN}/${name}"
    chmod +x "${BIN}/${name}"
  else
    CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" GOARM=5 \
      go build -trimpath -ldflags "-s -w" -o "${BIN}/${name}" .
  fi
  echo "    ${name} ($(du -h "${BIN}/${name}" | cut -f1 | tr -d '[:space:]'))"

  dir="${STAGE}/${key}"
  mkdir -p "${dir}/server/dist"
  cp "${BIN}/${name}" "${dir}/server/dist/${name}"
  stage_common "${dir}"
  "${MANIFEST_TOOL}" -in "${ROOT}/plugin.json" -platform "${key}" -out "${dir}/plugin.json" >/dev/null

  package_dir "${dir}" "${DIST}/${PLUGIN_ID}-${VERSION}-${key}.tar.gz"
done

# Every binary also sits in its stage directory, which stays for inspection.
rm -rf "${MANIFEST_TOOL}" "${BIN}"

echo "packages:"
for file in "${OUTPUTS[@]}"; do
  printf "  %-6s %s\n" "$(du -h "${file}" | cut -f1 | tr -d '[:space:]')" "${file#"${ROOT}/"}"
done
