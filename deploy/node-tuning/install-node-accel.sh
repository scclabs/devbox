#!/usr/bin/env bash
# Node acceleration helper for DevBox GPU/inference worker nodes (P0 & P2).
#
# Modes:
#   --check            Read-only audit of NVMe, igzip, containerd, Spegel certs.d, and stargz
#   --phase p0         Install Intel ISA-L igzip (3-4x gzip unpack speedup) and verify containerd
#   --phase p2         Install/enable containerd-stargz-grpc + configure containerd stargz snapshotter
#   --rollback-stargz  Switch containerd CRI snapshotter back to overlayfs and restart containerd
#
# Environment overrides:
#   STARGZ_VERSION     stargz-snapshotter release tag (default: v0.16.3)
#   STARGZ_TARBALL     Optional local path to pre-downloaded stargz-snapshotter tarball (air-gapped)
#   CONTAINERD_CONFIG  Path to containerd config (default: /etc/containerd/config.toml)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
STARGZ_VERSION="${STARGZ_VERSION:-v0.16.3}"
STARGZ_TARBALL="${STARGZ_TARBALL:-}"
CONTAINERD_CONFIG="${CONTAINERD_CONFIG:-/etc/containerd/config.toml}"
STARGZ_CONFIG="/etc/containerd-stargz-grpc/config.toml"
STARGZ_SERVICE="/etc/systemd/system/stargz-snapshotter.service"
STARGZ_SOCK="/run/containerd-stargz-grpc/containerd-stargz-grpc.sock"

usage() {
  cat <<'EOF'
Usage: install-node-accel.sh [--check | --phase p0 | --phase p2 | --rollback-stargz]
EOF
}

require_root() {
  if [[ "${EUID}" -ne 0 ]]; then
    echo "error: this operation must be run as root" >&2
    exit 1
  fi
}

check_node() {
  echo "=== DevBox Node Acceleration Audit ==="
  echo -n "Kernel:       "; uname -r
  echo -n "containerd:   "; containerd --version 2>/dev/null || echo "NOT FOUND"
  echo -n "igzip:        "
  if command -v igzip >/dev/null 2>&1; then
    igzip --version 2>&1 | head -n 1
  else
    echo "MISSING (install isal / isa-l for 3-4x gzip unpack speedup)"
  fi

  if [[ -f "${CONTAINERD_CONFIG}" ]]; then
    echo "--- containerd config (${CONTAINERD_CONFIG}) ---"
    grep -E "discard_unpacked_layers|max_concurrent_downloads|snapshotter|config_path|proxy_plugins\.stargz" "${CONTAINERD_CONFIG}" || true
  else
    echo "WARN: ${CONTAINERD_CONFIG} not found"
  fi

  echo "--- /var/lib/containerd disk ---"
  df -hT /var/lib/containerd 2>/dev/null || true

  echo "--- Spegel /etc/containerd/certs.d ---"
  ls -la /etc/containerd/certs.d 2>/dev/null || echo "(empty)"

  echo "--- stargz-snapshotter ---"
  if systemctl is-active --quiet stargz-snapshotter 2>/dev/null; then
    echo "systemd:      active"
  else
    echo "systemd:      inactive/not installed"
  fi
  if command -v ctr >/dev/null 2>&1; then
    ctr plugins ls 2>/dev/null | grep -E "stargz|nri" || true
  fi
}

install_igzip() {
  if command -v igzip >/dev/null 2>&1; then
    echo "igzip already installed: $(igzip --version 2>&1 | head -n 1)"
    return 0
  fi
  if command -v apt-get >/dev/null 2>&1; then
    apt-get update
    apt-get install -y --no-install-recommends isal
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y isa-l
  elif command -v yum >/dev/null 2>&1; then
    yum install -y isa-l
  else
    echo "error: unsupported package manager; install Intel ISA-L (igzip) manually" >&2
    exit 1
  fi
  command -v igzip >/dev/null 2>&1
  echo "Installed igzip: $(igzip --version 2>&1 | head -n 1)"
}

install_p0() {
  require_root
  install_igzip
  echo "Restarting containerd so archive/compression picks up igzip..."
  systemctl restart containerd
  check_node
}

install_stargz_binary() {
  if [[ -x /usr/local/bin/containerd-stargz-grpc ]]; then
    echo "containerd-stargz-grpc already installed at /usr/local/bin/containerd-stargz-grpc"
    return 0
  fi
  local arch tarball tmpdir
  case "$(uname -m)" in
    x86_64)  arch="amd64" ;;
    aarch64) arch="arm64" ;;
    *)       echo "error: unsupported arch $(uname -m)" >&2; exit 1 ;;
  esac
  tmpdir="$(mktemp -d)"
  trap 'rm -rf "${tmpdir}"' RETURN

  if [[ -n "${STARGZ_TARBALL}" ]]; then
    tarball="${STARGZ_TARBALL}"
  else
    tarball="${tmpdir}/stargz-snapshotter.tar.gz"
    local url="https://github.com/containerd/stargz-snapshotter/releases/download/${STARGZ_VERSION}/stargz-snapshotter-${STARGZ_VERSION}-linux-${arch}.tar.gz"
    echo "Downloading ${url}..."
    curl -fsSL "${url}" -o "${tarball}"
  fi
  tar -C /usr/local/bin -xzf "${tarball}" containerd-stargz-grpc ctr-remote
  chmod 0755 /usr/local/bin/containerd-stargz-grpc /usr/local/bin/ctr-remote
}

configure_containerd_stargz() {
  if [[ ! -f "${CONTAINERD_CONFIG}" ]]; then
    echo "error: ${CONTAINERD_CONFIG} not found" >&2
    exit 1
  fi
  cp -a "${CONTAINERD_CONFIG}" "${CONTAINERD_CONFIG}.bak.$(date +%Y%m%d%H%M%S)"

  # Ensure [proxy_plugins.stargz] exists.
  if ! grep -q '\[proxy_plugins\.stargz\]' "${CONTAINERD_CONFIG}"; then
    cat >> "${CONTAINERD_CONFIG}" <<EOF

[proxy_plugins]
  [proxy_plugins.stargz]
    type = "snapshot"
    address = "${STARGZ_SOCK}"
EOF
  fi

  # Uncomment or update snapshotter = "stargz" under CRI images plugin.
  if grep -qE '^\s*#?\s*snapshotter\s*=' "${CONTAINERD_CONFIG}"; then
    sed -i -E 's|^(\s*)#?\s*snapshotter\s*=.*|\1snapshotter = "stargz"|' "${CONTAINERD_CONFIG}"
  else
    echo "WARN: no snapshotter line found in ${CONTAINERD_CONFIG}; add 'snapshotter = \"stargz\"' under [plugins.\"io.containerd.cri.v1.images\"]" >&2
  fi
}

install_p2() {
  require_root
  install_stargz_binary

  install -d -m 0755 /etc/containerd-stargz-grpc
  if [[ -f "${SCRIPT_DIR}/stargz-snapshotter-config.toml" ]]; then
    install -m 0644 "${SCRIPT_DIR}/stargz-snapshotter-config.toml" "${STARGZ_CONFIG}"
  else
    echo "error: missing ${SCRIPT_DIR}/stargz-snapshotter-config.toml" >&2
    exit 1
  fi
  if [[ -f "${SCRIPT_DIR}/stargz-snapshotter.service" ]]; then
    install -m 0644 "${SCRIPT_DIR}/stargz-snapshotter.service" "${STARGZ_SERVICE}"
  else
    echo "error: missing ${SCRIPT_DIR}/stargz-snapshotter.service" >&2
    exit 1
  fi

  systemctl daemon-reload
  systemctl enable --now stargz-snapshotter.service
  configure_containerd_stargz
  systemctl restart containerd

  if ctr plugins ls | grep -qE 'io\.containerd\.snapshotter\.v1\s+stargz.*ok'; then
    echo "Verified: containerd stargz snapshotter plugin is ok."
  else
    echo "WARN: stargz snapshotter plugin did not report 'ok'; inspect 'ctr plugins ls' and journalctl -u stargz-snapshotter" >&2
    exit 1
  fi
}

rollback_stargz() {
  require_root
  if [[ -f "${CONTAINERD_CONFIG}" ]]; then
    cp -a "${CONTAINERD_CONFIG}" "${CONTAINERD_CONFIG}.pre-rollback.$(date +%Y%m%d%H%M%S)"
    sed -i -E 's|^(\s*)snapshotter\s*=\s*"stargz"|\1snapshotter = "overlayfs"|' "${CONTAINERD_CONFIG}"
  fi
  systemctl restart containerd
  systemctl disable --now stargz-snapshotter.service 2>/dev/null || true
  echo "Rolled back containerd snapshotter to overlayfs (all standard OCI zstd:chunked images continue working)."
}

main() {
  if [[ $# -eq 0 ]]; then
    usage
    exit 2
  fi
  case "$1" in
    --check)
      check_node
      ;;
    --phase)
      if [[ $# -lt 2 ]]; then
        usage
        exit 2
      fi
      case "$2" in
        p0|P0) install_p0 ;;
        p2|P2) install_p2 ;;
        *)     usage; exit 2 ;;
      esac
      ;;
    --rollback-stargz)
      rollback_stargz
      ;;
    -h|--help)
      usage
      ;;
    *)
      usage
      exit 2
      ;;
  esac
}

main "$@"
