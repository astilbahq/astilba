# Ubuntu packages the host scripts install, each written name>=floor<<ceiling. A version is
# accepted when it is at least floor, the oldest known to work, and below ceiling, the lowest
# version a later upstream release could have. An exact version would break with each Ubuntu
# update, since the updates pocket lists only its newest version, while a later upstream release
# hasn't been checked. apt verifies whatever it installs against the sources' signing keys.
ubuntu_nftables='nftables>=1.0.9-1ubuntu0.1<<1.0.10~'
ubuntu_wireguard_tools='wireguard-tools>=1.0.20210914-1ubuntu4<<1.0.20210915~'
# Sets apt_resolved to the arguments, with each package written name>=floor<<ceiling replaced by
# name=version, where version is the newest in that range in the package lists apt_options names,
# as dpkg orders versions. Installing that exact version installs what was chosen. Other
# arguments pass through. Fails, naming the range, when no version in it is available.
apt_resolve() {
  local spec name floor ceiling versions package version index chosen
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
    versions=$(apt-cache "${apt_options[@]}" madison "$name") || return 1
    chosen=
    # madison lists only versions that a source serves, never one dpkg alone knows, such as a
    # removed package's. A line from a source package's index ends in Sources instead.
    while IFS='|' read -r package version index; do
      package=${package//[[:space:]]/}
      version=${version//[[:space:]]/}
      [[ "$package" == "$name" && "$index" == *' Packages' ]] || continue
      dpkg --compare-versions "$version" ge "$floor" && dpkg --compare-versions "$version" lt "$ceiling" || continue
      [[ -z "$chosen" ]] || dpkg --compare-versions "$version" gt "$chosen" || continue
      chosen=$version
    done <<< "$versions"
    if [[ -z "$chosen" ]]; then
      printf 'No %s version at or above %s and below %s is available from these package sources.\n' "$name" "$floor" "$ceiling" >&2
      return 1
    fi
    apt_resolved+=("$name=$chosen")
  done
}
