# Ubuntu packages the host scripts install, each written name>=floor<<ceiling. A version is
# accepted when it is at least floor, the oldest known to work, and below ceiling, the lowest
# version a later upstream release could have. An exact version would break with each Ubuntu
# update, since the updates pocket lists only its newest version, while a later upstream release
# hasn't been checked.
ubuntu_nftables='nftables>=1.0.9-1ubuntu0.1<<1.0.10~'
ubuntu_wireguard_tools='wireguard-tools>=1.0.20210914-1ubuntu4<<1.0.20210915~'
# Sets apt_resolved to the arguments, with each package written name>=floor<<ceiling replaced by
# name=version, where version is apt's own candidate from the package lists apt_options names,
# so the host's pinning still applies and a suite Ubuntu marks NotAutomatic, such as -proposed,
# isn't taken. Installing that exact version installs what was checked. Other arguments pass
# through. Fails, naming the range, when the candidate is outside it, as dpkg orders versions.
apt_resolve() {
  local spec name floor ceiling policy candidate
  apt_resolved=()
  for spec in "$@"; do
    if [[ "$spec" != *'>='*'<<'* ]]; then
      apt_resolved+=("$spec")
      continue
    fi
    name=${spec%%>=*}
    floor=${spec#*>=}
    floor=${floor%%<<*}
    ceiling=${spec##*<<}
    # apt translates the field names it prints.
    policy=$(LC_ALL=C apt-cache "${apt_options[@]}" policy "$name") || return 1
    candidate=$(sed -n 's/^  Candidate: //p' <<< "$policy")
    if [[ -z "$candidate" || "$candidate" == '(none)' ]] || ! dpkg --compare-versions "$candidate" ge "$floor" || ! dpkg --compare-versions "$candidate" lt "$ceiling"; then
      printf 'These package sources offer %s %s, but a version at or above %s and below %s is needed.\n' "$name" "${candidate:-(none)}" "$floor" "$ceiling" >&2
      return 1
    fi
    apt_resolved+=("$name=$candidate")
  done
}
