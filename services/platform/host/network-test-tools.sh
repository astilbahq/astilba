#!/usr/bin/env bash
set -euo pipefail
: "${ASTILBA_DISPOSABLE_HOST:?Install only on the explicitly disposable native fixture host.}"
[[ $ASTILBA_DISPOSABLE_HOST == 1 && $EUID == 0 ]]
source /etc/os-release
[[ $ID == ubuntu && $VERSION_ID == 24.04 ]]
apt-get update
# The same version ranges as network-tools.sh, which ships to hosts.
apt_options=()
source "$(dirname -- "${BASH_SOURCE[0]}")/ubuntu-packages.sh"
apt_resolve "$ubuntu_wireguard_tools" "$ubuntu_nftables"
DEBIAN_FRONTEND=noninteractive apt-get install --yes --no-remove --no-install-recommends "${apt_resolved[@]}"
modprobe wireguard
