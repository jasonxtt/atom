#!/usr/bin/env bash
# Assembles the six atom packages from parts that are already built (atomdns, WebUI), builds sing-box,
# sing-box-ref1nd, mihomo and atom-installer for all targets, and writes the install.sh that goes with them. Nothing is published.
# atomdns is built on the Linux build host (release-build.yml); its artifacts are read from --atomdns-dir.
#
#   installer/scripts/build-package.sh --version 0.1.0 --atomdns-dir DIR \
#       [--webui FILE] [--atomdns-version STR] [--config DIR] [--sing-box-dir DIR] [--sing-box-version STR] \
#       [--sing-box-bin DIR] [--ref1nd-dir DIR] [--ref1nd-version STR] [--ref1nd-bin DIR]
#       [--repo owner/name] [--out DIR] [--signing-key FILE]
#
# DIR holds atomdns-linux-<variant>.tar.gz (each with an `atomdns` program in it) and atom-webui.tar.gz.
# Package <- atomdns variant:
#   amd64 <- amd64,  amd64-v3 <- amd64-v3,  arm64 <- arm64-gnu,
#   amd64-musl <- amd64-musl,  amd64-v3-musl <- amd64-v3-musl,  arm64-musl <- arm64
# atom-installer is static (CGO_ENABLED=0, GOAMD64=v1 for amd64), one build per base architecture, so even on a
# non-v3 host it runs cleanly to report an error instead of crashing with SIGILL.
# mihomo is static (CGO_ENABLED=0) with the upstream release tag with_gvisor (Tailscale nodes need it), built for amd64 (GOAMD64=v1), amd64-v3 (GOAMD64=v3), and arm64.
# sing-box without --sing-box-bin is cross-compiled here the same way, without the naive outbound (for development).
# With --sing-box-bin DIR it is taken from DIR/sing-box-<package> (one per package, built with naive on the Linux
# build host by build-sing-box.sh, which also writes DIR/sing-box-commit); the commit must match --sing-box-dir.
# sing-box-ref1nd (the reF1nd fork, default source the sing-box-ref1nd submodule) is built the same way: --ref1nd-bin
# DIR is a build-sing-box.sh output of --ref1nd-dir.
#
# Output (default installer/dist), for each of the six platforms amd64, amd64-v3, arm64, amd64-musl, amd64-v3-musl,
# arm64-musl:
#   atom-<version>-linux-<platform>.tar.gz        the full package, every proxy kernel in it (offline, Telegram)
#   atom-<version>-linux-<platform>-lite.tar.gz   the lite package, no proxy kernel (install.sh, online upgrade)
#   atom-<version>-kernel-<kernel>-linux-<platform>.gz   each kernel one by one, for the lite package
# and install.sh (this version and the sha256 of the packages written into it), SHA256SUMS.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALLER="$(cd "$HERE/.." && pwd)"
ATOM_ROOT="$(cd "$INSTALLER/.." && pwd)"
SIGNING_KEY="${ATOM_RELEASE_SIGNING_KEY_FILE:-}"
VERSION="" ATOMDNS_DIR="" WEBUI="" ATOMDNS_VERSION="unknown" SINGBOX_VERSION="" SINGBOX_BIN=""
REF1ND_DIR="$ATOM_ROOT/sing-box-ref1nd" REF1ND_VERSION="" REF1ND_BIN=""
CONFIG="$ATOM_ROOT/atomdns/config" SINGBOX_DIR="$ATOM_ROOT/sing-box" MIHOMO_DIR="$ATOM_ROOT/mihomo" REPO="jasonxtt/atom" OUT="$INSTALLER/dist"

while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --atomdns-dir) ATOMDNS_DIR="$2"; shift 2 ;;
    --webui) WEBUI="$2"; shift 2 ;;
    --atomdns-version) ATOMDNS_VERSION="$2"; shift 2 ;;
    --config) CONFIG="$2"; shift 2 ;;
    --sing-box-dir) SINGBOX_DIR="$2"; shift 2 ;;
    --sing-box-version) SINGBOX_VERSION="$2"; shift 2 ;;
    --sing-box-bin) SINGBOX_BIN="$2"; shift 2 ;;
    --ref1nd-dir) REF1ND_DIR="$2"; shift 2 ;;
    --ref1nd-version) REF1ND_VERSION="$2"; shift 2 ;;
    --ref1nd-bin) REF1ND_BIN="$2"; shift 2 ;;
    --repo) REPO="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    --signing-key) SIGNING_KEY="$2"; shift 2 ;;
    *) echo "unknown argument $1" >&2; exit 2 ;;
  esac
done
[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "--version X.Y.Z is required" >&2; exit 2; }
[ -d "$ATOMDNS_DIR" ] || { echo "--atomdns-dir DIR is required" >&2; exit 2; }
[ -n "$WEBUI" ] || WEBUI="$ATOMDNS_DIR/atom-webui.tar.gz"
[ -f "$WEBUI" ] || { echo "missing WebUI package: '$WEBUI'" >&2; exit 2; }
[ -f "$SINGBOX_DIR/release/LDFLAGS" ] || { echo "no sing-box source at $SINGBOX_DIR (git submodule update --init)" >&2; exit 2; }
[ -n "$SINGBOX_VERSION" ] || SINGBOX_VERSION="$(git -C "$SINGBOX_DIR" describe --tags 2>/dev/null | sed 's/^v//' || true)"
[ -n "$SINGBOX_VERSION" ] || SINGBOX_VERSION=unknown
[ -f "$REF1ND_DIR/release/LDFLAGS" ] || { echo "no sing-box-ref1nd source at $REF1ND_DIR (git submodule update --init)" >&2; exit 2; }
[ -n "$REF1ND_VERSION" ] || REF1ND_VERSION="$(git -C "$REF1ND_DIR" describe --tags 2>/dev/null | sed 's/^v//' || true)"
[ -n "$REF1ND_VERSION" ] || REF1ND_VERSION=unknown
[ -f "$MIHOMO_DIR/go.mod" ] || { echo "no mihomo source at $MIHOMO_DIR (git submodule update --init)" >&2; exit 2; }
MIHOMO_VERSION="$(git -C "$MIHOMO_DIR" describe --tags --always)"
[ -f "$CONFIG/config_custom.yaml" ] || { echo "no configuration at $CONFIG" >&2; exit 2; }

# package name -> GOARCH:arch_variant:atomdns_variant
PACKAGES="amd64:amd64::amd64 amd64-v3:amd64:v3:amd64-v3 arm64:arm64::arm64-gnu amd64-musl:amd64::amd64-musl amd64-v3-musl:amd64:v3:amd64-v3-musl arm64-musl:arm64::arm64"
for p in $PACKAGES; do
  v="${p##*:}"
  [ -f "$ATOMDNS_DIR/atomdns-linux-$v.tar.gz" ] || { echo "missing $ATOMDNS_DIR/atomdns-linux-$v.tar.gz" >&2; exit 2; }
done

# prebuilt: DIR (a build-sing-box.sh output) must be of the source's commit and have every package
check_prebuilt() {
  local bin="$1" src="$2" opt="$3"
  [ -d "$bin" ] || { echo "$opt $bin is not a directory" >&2; exit 2; }
  want_commit="$(git -C "$src" rev-parse HEAD 2>/dev/null || echo unknown)"
  [ "$(cat "$bin/sing-box-commit" 2>/dev/null || true)" = "$want_commit" ] || \
    { echo "$bin/sing-box-commit does not match the commit $want_commit of $src; rebuild with build-sing-box.sh" >&2; exit 2; }
  for p in $PACKAGES; do
    [ -f "$bin/sing-box-${p%%:*}" ] || { echo "missing $bin/sing-box-${p%%:*}" >&2; exit 2; }
  done
}
[ -z "$SINGBOX_BIN" ] || check_prebuilt "$SINGBOX_BIN" "$SINGBOX_DIR" --sing-box-bin
[ -z "$REF1ND_BIN" ] || check_prebuilt "$REF1ND_BIN" "$REF1ND_DIR" --ref1nd-bin

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }
commit() { git -C "$1" rev-parse --short HEAD 2>/dev/null || echo unknown; }

STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"
UPDATE_PUBLIC_KEY=""
HOST_INSTALLER=""
if [ -n "$SIGNING_KEY" ]; then
  SIGNING_KEY="$(cd "$(dirname "$SIGNING_KEY")" && pwd)/$(basename "$SIGNING_KEY")"
  HOST_INSTALLER="$STAGE/host-atom-installer"
  (cd "$INSTALLER" && go build -o "$HOST_INSTALLER" .)
  UPDATE_PUBLIC_KEY="$("$HOST_INSTALLER" update-public-key "$SIGNING_KEY")"
fi
rm -f "$OUT/atom-update-manifest.json"

# Check every atomdns before anything is built: right architecture (ELF e_machine: x86_64 0x3e, aarch64 0xb7),
# glibc packages need nothing newer than Ubuntu 22.04's glibc 2.35, musl packages must not reference glibc at all.
for p in $PACKAGES; do
  IFS=: read -r pkgname arch arch_variant variant <<<"$p"
  mkdir -p "$STAGE/x-$variant"
  tar -xzf "$ATOMDNS_DIR/atomdns-linux-$variant.tar.gz" -C "$STAGE/x-$variant"
  bin="$STAGE/x-$variant/atomdns"
  [ -f "$bin" ] || { echo "atomdns-linux-$variant.tar.gz has no atomdns in it" >&2; exit 2; }
  want=3e; [ "$arch" = arm64 ] && want=b7
  got="$(od -An -tx1 -j18 -N2 "$bin" | tr -d ' \n')"
  [ "$got" = "${want}00" ] || { echo "atomdns-linux-$variant.tar.gz: ELF machine $got, expected ${want}00 for $arch" >&2; exit 2; }
  syms="$(strings -a "$bin" | grep -oE 'GLIBC_[0-9]+\.[0-9]+' | sed 's/GLIBC_//' | sort -uV || true)"
  case "$pkgname" in
    *-musl) [ -z "$syms" ] || { echo "atomdns-linux-$variant.tar.gz is for musl but references glibc" >&2; exit 2; } ;;
    *) need="$(printf '%s\n' "$syms" | tail -1)"
       if [ -n "$need" ] && [ "$(printf '%s\n2.35\n' "$need" | sort -V | tail -1)" != "2.35" ]; then
         echo "atomdns-linux-$variant.tar.gz needs glibc $need, newer than Ubuntu 22.04's 2.35; use the release-build.yml artifact" >&2; exit 2
       fi ;;
  esac
done

# Prebuilt sing-box: right architecture and, for musl packages, no glibc symbols.
for prebuilt in $SINGBOX_BIN $REF1ND_BIN; do
  for p in $PACKAGES; do
    IFS=: read -r pkgname arch arch_variant variant <<<"$p"
    bin="$prebuilt/sing-box-$pkgname"
    want=3e; [ "$arch" = arm64 ] && want=b7
    got="$(od -An -tx1 -j18 -N2 "$bin" | tr -d ' \n')"
    [ "$got" = "${want}00" ] || { echo "$bin: ELF machine $got, expected ${want}00 for $arch" >&2; exit 2; }
    case "$pkgname" in
      *-musl) [ -z "$(strings -a "$bin" | grep -oE 'GLIBC_[0-9]+' | head -1 || true)" ] || { echo "$bin is for musl but references glibc" >&2; exit 2; } ;;
      *) need="$(strings -a "$bin" | grep -oE 'GLIBC_[0-9]+\.[0-9]+' | sed 's/GLIBC_//' | sort -uV | tail -1 || true)"
         if [ -n "$need" ] && [ "$(printf '%s\n2.35\n' "$need" | sort -V | tail -1)" != "2.35" ]; then
           echo "$bin needs glibc $need, newer than Ubuntu 22.04's 2.35" >&2; exit 2
         fi ;;
    esac
  done
done

(cd "$INSTALLER" && go vet ./... && go test ./...)
for arch in amd64 arm64; do
  mkdir -p "$STAGE/build/$arch"
  goamd64=""; [ "$arch" = amd64 ] && goamd64=v1
  (cd "$INSTALLER" && env CGO_ENABLED=0 GOOS=linux GOARCH="$arch" ${goamd64:+GOAMD64="$goamd64"} \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION -X main.updatePublicKey=$UPDATE_PUBLIC_KEY" \
    -o "$STAGE/build/$arch/atom-installer" .)
done
for target in amd64:amd64:v1 amd64-v3:amd64:v3 arm64:arm64:; do
  IFS=: read -r buildkey arch goamd64 <<<"$target"
  mkdir -p "$STAGE/build/$buildkey"
  [ -n "$SINGBOX_BIN" ] || (cd "$SINGBOX_DIR" && env CGO_ENABLED=0 GOOS=linux GOARCH="$arch" ${goamd64:+GOAMD64="$goamd64"} \
    go build -trimpath \
    -tags "$(cat "$HERE/sing-box-tags")" \
    -ldflags "-s -w -X github.com/sagernet/sing-box/constant.Version=$SINGBOX_VERSION $(cat release/LDFLAGS)" \
    -o "$STAGE/build/$buildkey/sing-box" ./cmd/sing-box)
  [ -n "$REF1ND_BIN" ] || (cd "$REF1ND_DIR" && env CGO_ENABLED=0 GOOS=linux GOARCH="$arch" ${goamd64:+GOAMD64="$goamd64"} \
    go build -trimpath \
    -tags "$(cat "$HERE/sing-box-tags")" \
    -ldflags "-s -w -X github.com/sagernet/sing-box/constant.Version=$REF1ND_VERSION $(cat release/LDFLAGS)" \
    -o "$STAGE/build/$buildkey/sing-box-ref1nd" ./cmd/sing-box)
  (cd "$MIHOMO_DIR" && env CGO_ENABLED=0 GOOS=linux GOARCH="$arch" ${goamd64:+GOAMD64="$goamd64"} \
    go build -trimpath -tags with_gvisor \
    -ldflags "-s -w -X github.com/metacubex/mihomo/constant.Version=$MIHOMO_VERSION" \
    -o "$STAGE/build/$buildkey/mihomo" .)
done

if tar --version 2>/dev/null | grep -q GNU; then
  mktar() { tar -C "$1" --owner=0 --group=0 --numeric-owner -czf "$2" "$3"; }
else
  mktar() { COPYFILE_DISABLE=1 tar -C "$1" --no-xattrs --no-mac-metadata --uid 0 --gid 0 --uname root --gname root -czf "$2" "$3"; }
fi

SINGBOX_NAIVE=false; [ -z "$SINGBOX_BIN" ] || SINGBOX_NAIVE=true
REF1ND_NAIVE=false; [ -z "$REF1ND_BIN" ] || REF1ND_NAIVE=true
SHAS=""
for p in $PACKAGES; do
  IFS=: read -r pkgname arch arch_variant variant <<<"$p"
  libc=glibc; case "$pkgname" in *-musl) libc=musl ;; esac
  buildkey="$arch"; [ "$arch_variant" = v3 ] && buildkey="amd64-v3"
  NAME="atom-$VERSION"
  PKG="$STAGE/$pkgname/$NAME"
  mkdir -p "$PKG/bin" "$PKG/config"
  cp "$STAGE/x-$variant/atomdns" "$PKG/bin/atomdns"
  cp "$STAGE/build/$buildkey/mihomo" "$STAGE/build/$arch/atom-installer" "$PKG/bin/"
  if [ -n "$SINGBOX_BIN" ]; then cp "$SINGBOX_BIN/sing-box-$pkgname" "$PKG/bin/sing-box"; else cp "$STAGE/build/$buildkey/sing-box" "$PKG/bin/sing-box"; fi
  if [ -n "$REF1ND_BIN" ]; then cp "$REF1ND_BIN/sing-box-$pkgname" "$PKG/bin/sing-box-ref1nd"; else cp "$STAGE/build/$buildkey/sing-box-ref1nd" "$PKG/bin/sing-box-ref1nd"; fi
  cp "$WEBUI" "$PKG/atom-webui.tar.gz"
  chmod 0755 "$PKG"/bin/*
  (cd "$CONFIG" && tar -cf - --exclude README.md --exclude .DS_Store .) | (cd "$PKG/config" && tar -xf -)
  variant_line=""
  [ -z "$arch_variant" ] || variant_line=$'\n  "variant": "'"$arch_variant"'",'
  cat > "$PKG/manifest.json" <<JSON
{
  "version": "$VERSION",
  "arch": "$arch",${variant_line}
  "libc": "$libc",
  "built_at": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "atomdns": {"version": "$ATOMDNS_VERSION", "commit": "$(commit "$ATOM_ROOT/atomdns")", "sha256": "$(sha256 "$PKG/bin/atomdns")"},
  "sing-box": {"commit": "$(commit "$SINGBOX_DIR")", "naive": $SINGBOX_NAIVE, "sha256": "$(sha256 "$PKG/bin/sing-box")"},
  "sing-box-ref1nd": {"commit": "$(commit "$REF1ND_DIR")", "naive": $REF1ND_NAIVE, "sha256": "$(sha256 "$PKG/bin/sing-box-ref1nd")"},
  "mihomo": {"commit": "$(commit "$MIHOMO_DIR")", "sha256": "$(sha256 "$PKG/bin/mihomo")"},
  "webui": {"sha256": "$(sha256 "$PKG/atom-webui.tar.gz")"},
  "installer": {"commit": "$(commit "$ATOM_ROOT")", "sha256": "$(sha256 "$PKG/bin/atom-installer")"}
}
JSON
  sed -e "s|@VERSION@|$VERSION|g" -e "s|@REPO@|$REPO|g" -e "s|@BUNDLED@|1|g" \
      -e "s|@SHA256_AMD64@||g" -e "s|@SHA256_AMD64_V3@||g" -e "s|@SHA256_ARM64@||g" \
      -e "s|@SHA256_AMD64_MUSL@||g" -e "s|@SHA256_AMD64_V3_MUSL@||g" -e "s|@SHA256_ARM64_MUSL@||g" \
      -e "s|@FULL_SHA256_[A-Z0-9_]*@||g" \
      "$HERE/install.sh.in" > "$PKG/install.sh"
  chmod 0755 "$PKG/install.sh"
  bash -n "$PKG/install.sh"
  # The lite package: the same without the kernels.
  mkdir -p "$STAGE/$pkgname-lite"
  cp -a "$PKG" "$STAGE/$pkgname-lite/$NAME"
  rm -f "$STAGE/$pkgname-lite/$NAME/bin/sing-box" "$STAGE/$pkgname-lite/$NAME/bin/sing-box-ref1nd" "$STAGE/$pkgname-lite/$NAME/bin/mihomo"
  for kernel in sing-box sing-box-ref1nd mihomo; do
    KERNEL="$OUT/$NAME-kernel-$kernel-linux-$pkgname.gz"
    gzip -n -9 -c "$PKG/bin/$kernel" > "$KERNEL"
    echo "built $KERNEL ($(du -h "$KERNEL" | cut -f1))"
  done
  for kind in full lite; do
    dir="$STAGE/$pkgname"; ARCHIVE="$OUT/$NAME-linux-$pkgname.tar.gz"
    [ "$kind" = full ] || { dir="$STAGE/$pkgname-lite"; ARCHIVE="$OUT/$NAME-linux-$pkgname-lite.tar.gz"; }
    if [ -n "$SIGNING_KEY" ]; then
      "$HOST_INSTALLER" sign-package "$SIGNING_KEY" "$dir/$NAME" "$VERSION" "$arch" "$libc" ${arch_variant:+"$arch_variant"}
    fi
    rm -f "$ARCHIVE"
    mktar "$dir" "$ARCHIVE" "$NAME"
    SHAS="$SHAS $kind-$pkgname=$(sha256 "$ARCHIVE")"
    echo "built $ARCHIVE ($(du -h "$ARCHIVE" | cut -f1))"
  done
done

sha_of() { for e in $SHAS; do if [ "${e%%=*}" = "$1" ]; then echo "${e#*=}"; fi; done; }
subst=()
for p in $PACKAGES; do
  pkgname="${p%%:*}"
  key="$(printf '%s' "$pkgname" | tr 'a-z-' 'A-Z_')"
  subst+=(-e "s|@SHA256_$key@|$(sha_of "lite-$pkgname")|g" -e "s|@FULL_SHA256_$key@|$(sha_of "full-$pkgname")|g")
done
sed -e "s|@VERSION@|$VERSION|g" -e "s|@REPO@|$REPO|g" -e "s|@BUNDLED@|0|g" "${subst[@]}" \
    "$HERE/install.sh.in" > "$OUT/install.sh"
chmod 0755 "$OUT/install.sh"
bash -n "$OUT/install.sh"
(cd "$OUT" && : > SHA256SUMS
 for p in $PACKAGES; do
   for f in "atom-$VERSION-linux-${p%%:*}.tar.gz" "atom-$VERSION-linux-${p%%:*}-lite.tar.gz" \
       "atom-$VERSION-kernel-sing-box-linux-${p%%:*}.gz" "atom-$VERSION-kernel-sing-box-ref1nd-linux-${p%%:*}.gz" \
       "atom-$VERSION-kernel-mihomo-linux-${p%%:*}.gz"; do
     printf '%s  %s\n' "$(sha256 "$f")" "$f" >> SHA256SUMS
   done
 done
 printf '%s  %s\n' "$(sha256 install.sh)" install.sh >> SHA256SUMS)
echo "wrote $OUT/install.sh, $OUT/SHA256SUMS"

if [ -n "$SIGNING_KEY" ]; then
  "$HOST_INSTALLER" sign-update "$SIGNING_KEY" "$OUT" "$VERSION"
  (cd "$OUT" && printf '%s  %s\n' "$(sha256 atom-update-manifest.json)" atom-update-manifest.json >> SHA256SUMS)
  echo "wrote $OUT/atom-update-manifest.json"
fi
