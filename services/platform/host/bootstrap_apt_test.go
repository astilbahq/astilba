package host

import (
	"bytes"
	"cmp"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fakeAptGet records each call as the sources it used ("host", or a fallback archive's URI),
// whether its package lists started from the host's, and its arguments.
//   - An update fails, as apt-get's does, when its sources are listed in FAILING, PARTIAL or
//     DEAD. Except for FAILING, it first writes the release files of noble and its updates and
//     security suites: current, unless the sources are in STALE (security a month old) or
//     PREPOCKET (a pre-release noble).
//   - A download fails after a FAILING or DEAD update, and always when DOWNLOAD_FAILS is set.
//   - Unless NOTHING_NEEDED is set, a package needs downloading.
//   - An archive listed in SUBSTITUTED serves -proposed as -security.
//   - EXTRAS adds to the host's sources: "ppa", a third-party repository; "backports", or
//     "backports-resolute" for one that serves another release; "stale-mirror", a second Ubuntu
//     repository whose security index is a month old; "release-file", a noble with a Release
//     file rather than an InRelease.
//
// Installed as apt-cache, its madison lists the nftables versions a source serves: noble's
// 1.0.9-1build1, below the floor; 1.0.9-1ubuntu0.2 in noble-updates; a source package's newer
// 1.0.9-1ubuntu0.3, which isn't a binary; and a later upstream release in backports. Sources in
// OLD serve only noble's, and sources in NEWER only later upstream releases.
const fakeAptGet = `#!/usr/bin/env bash
source=host
for argument in "$@"; do
  case $argument in
    Dir::Etc::SourceParts=*)
      file=${argument#*=}/ubuntu.sources
      source=$(awk '/^URIs:/ { print $2; exit }' "$file")
      cp "$file" "$SAVED/$(printf '%s' "$source" | tr -c 'A-Za-z0-9' _)" ;;
    Dir::State::Lists=*) lists=${argument#*=} ;;
  esac
done
seeded=unseeded
[[ ! -e $lists/host_InRelease ]] || seeded=seeded
tag=$(printf '%s' "$source" | tr -c 'A-Za-z0-9' _)
listed() { for listed in $1; do [[ $listed == "$2" ]] && return 0; done; return 1; }
extra() { [[ $source == host ]] && listed "$EXTRAS" "$1"; }
index() { echo "$1 $2 $3 $4 ${lists}/$5_dists_$2_main_binary-amd64_Packages.lz4 main/binary-amd64/Packages $6"; }
release() { printf 'Origin: Ubuntu\nDate: %s\n' "$3" > "$lists/$1_dists_$2_${4:-InRelease}"; }
printf '%s %s %s\n' "$source" "$seeded" "$*" >> "$LOG"
if [[ ${0##*/} == apt-cache ]]; then
  [[ " $* " == *" madison nftables " ]] || exit 100
  uri=$source
  [[ $uri != host ]] || uri=http://archive.ubuntu.com/ubuntu
  line() { printf '  nftables | %s | %s %s\n' "$1" "$uri" "$2"; }
  if listed "$OLD" "$source"; then
    line 1.0.9-1build1 'noble/main amd64 Packages'
  elif listed "$NEWER" "$source"; then
    line 1.0.10~rc1-1 'noble-updates/main amd64 Packages'
    line 1.0.10-1 'noble-updates/main amd64 Packages'
    line 1:1.0.9-1 'noble-backports/main amd64 Packages'
  else
    line 1.0.11-1 'noble-backports/main amd64 Packages'
    line 1.0.9-1ubuntu0.3 'noble-updates/main Sources'
    line 1.0.9-1ubuntu0.2 'noble-updates/main amd64 Packages'
    line 1.0.9-1build1 'noble/main amd64 Packages'
  fi
  exit 0
fi
case " $* " in
  *" indextargets "*)
    for release in noble noble-updates noble-security; do
      suite=$release
      [[ $release != noble-security ]] || ! listed "$SUBSTITUTED" "$source" || suite=noble-proposed
      index "$source" "$release" "$suite" noble "$tag" Ubuntu
    done
    ! extra ppa || index https://ppa.test/ubuntu noble noble noble ppa "LP-PPA-example noble"
    ! extra backports || index "$source" noble-backports noble-backports noble "$tag" Ubuntu
    ! extra backports-resolute || index "$source" noble-backports resolute-backports resolute "$tag" Ubuntu
    ! extra stale-mirror || index https://stale.test/ubuntu noble-security noble-security noble stale Ubuntu ;;
  *" --print-uris "*)
    printf "'file:/tmp/docker.deb' docker.deb 1 \n"
    [[ -n $NOTHING_NEEDED ]] || printf "'http://archive.test/nftables.deb' nftables.deb 1 \n" ;;
  *" update "*)
    listed "$FAILING" "$source" && { touch "$SAVED/unrefreshed-$tag"; exit 100; }
    pocket="Thu, 25 Apr 2024 15:10:33 UTC" security=$(date -u -R)
    ! listed "$PREPOCKET" "$source" || pocket="Thu, 25 Apr 2024 09:00:00 UTC"
    ! listed "$STALE" "$source" || security=$(date -u -R --date '30 days ago')
    if extra release-file; then release "$tag" noble "$pocket" Release; else release "$tag" noble "$pocket"; fi
    release "$tag" noble-updates "$(date -u -R)"
    release "$tag" noble-security "$security"
    ! extra stale-mirror || release stale noble-security "$(date -u -R --date '30 days ago')"
    listed "$DEAD" "$source" && { touch "$SAVED/unrefreshed-$tag"; exit 100; }
    ! listed "$PARTIAL" "$source" || exit 100 ;;
  *" --download-only "*)
    [[ -z $DOWNLOAD_FAILS && ! -e "$SAVED/unrefreshed-$tag" ]] || exit 100 ;;
esac
exit 0
`

// Runs the served script's own apt functions against a fake apt-get, so which sources it tries,
// and in what order, can't drift from what ships.
func TestBootstrapTriesPinnedArchivesOnlyWhenHostSourcesFail(t *testing.T) {
	script := string(Bootstrap())
	die := regexp.MustCompile(`(?m)^die\(\) .*$`).FindString(script)
	apt := regexp.MustCompile(`(?ms)^ubuntu_keyring=.*?^apt_download\(\) \{.*?^\}$`).FindString(script)
	install := regexp.MustCompile(`(?m)^ +(DEBIAN_FRONTEND=noninteractive apt-get "\$\{apt_options\[@\]\}" .*install .*"\$\{apt_resolved\[@\]\}")$`).FindStringSubmatch(script)
	archives := regexp.MustCompile(`(?m)^ +fallback_archives=\(([^)]*)\) ;;$`).FindAllStringSubmatch(script, -1)
	if die == "" || apt == "" || install == nil || len(archives) != 2 {
		t.Fatal("the bootstrap no longer defines die, its apt functions, the runtime install and a fallback list per architecture")
	}
	// Both installs wait for dpkg's lock, which a fresh VM's unattended-upgrades often holds.
	for _, line := range regexp.MustCompile(`(?m)^ +DEBIAN_FRONTEND=noninteractive apt-get .* install .*$`).FindAllString(script, -1) {
		if !strings.Contains(line, `-o "DPkg::Lock::Timeout=$apt_lock_wait" install `) {
			t.Errorf("an install that doesn't wait for dpkg's lock: %s", line)
		}
	}
	amd64 := strings.Fields(archives[0][1])
	for _, test := range []struct {
		name          string
		failing       []string // Sources whose update fails, leaving nothing to download from.
		partial       []string // Sources whose update fails for an unrelated index.
		substituted   []string // Archives that serve another suite under a requested one's name.
		stale         []string // Sources whose security index is a month old.
		prePocket     []string // Sources that replay a pre-release noble.
		dead          []string // Sources whose indexes are current but which no longer answer.
		old           []string // Sources that serve only an nftables below the floor.
		newer         []string // Sources that serve only later upstream releases of nftables.
		extras        []string // What else the host's sources hold; see fakeAptGet.
		hostOnly      bool     // The operator gave --use-host-package-sources.
		absent        string   // Output that must not appear.
		downloadFails bool
		nothingNeeded bool
		used          string // The fallback archive the install uses, or empty for the host's sources.
		ok            bool
		output        string
	}{
		{name: "host sources work", ok: true},
		// A host that has every dependency needs no index, so an outage doesn't hold it up.
		{name: "nothing to download", nothingNeeded: true, failing: []string{"host"}, ok: true},
		// A dead third-party source must not send a host that can still get its packages elsewhere.
		{name: "an unrelated host source fails", partial: []string{"host"}, ok: true, output: "Some of this host's package indexes failed to refresh"},
		{name: "host sources fail", failing: []string{"host"}, used: amd64[0], ok: true},
		{name: "host sources and the first archive fail", failing: []string{"host", amd64[0]}, used: amd64[1], ok: true},
		{name: "the first archive serves another suite", failing: []string{"host"}, substituted: []string{amd64[0]}, used: amd64[1], ok: true, output: "served noble-security as suite noble-proposed"},
		// A source that serves an old security index, as a stale mirror or a replay can, isn't used.
		{name: "the host's security index is stale", stale: []string{"host"}, used: amd64[0], ok: true, output: "This host's Ubuntu package indexes are not current."},
		{name: "the first archive's security index is stale", failing: []string{"host"}, stale: []string{amd64[0]}, used: amd64[1], ok: true, output: "The newest noble-security index was published"},
		{name: "the first archive replays a pre-release noble", failing: []string{"host"}, prePocket: []string{amd64[0]}, used: amd64[1], ok: true, output: "predates Ubuntu 24.04."},
		// The 11 November case: the host's lists are recent, but its sources stopped answering.
		{name: "the host's sources stop answering", dead: []string{"host"}, used: amd64[0], ok: true, output: "This host's package sources failed. Trying"},
		// Only Ubuntu's repositories count: a PPA, and a backports suite, don't stop the host's sources.
		{name: "the host also has a PPA and backports", extras: []string{"ppa", "backports"}, ok: true},
		{name: "the host's noble is a Release file", extras: []string{"release-file"}, ok: true},
		// apt takes the newest versions, so a stale second mirror can't hold fixes back.
		{name: "a second Ubuntu mirror on the host is stale", extras: []string{"stale-mirror"}, ok: true},
		// Another release under a noble suite's name is refused, not skipped.
		{name: "the host's backports serves another release", extras: []string{"backports-resolute"}, used: amd64[0], ok: true, output: "served noble-backports as suite resolute-backports, codename resolute", absent: "--use-host-package-sources"},
		// An operator whose mirror lags on purpose takes its packages as they are, never a fallback's.
		{name: "--use-host-package-sources on a lagging mirror", hostOnly: true, stale: []string{"host"}, ok: true, output: "Warning: Ubuntu packages come only from this host's own package sources, as they are"},
		// Only stale indexes point to the option; other failures don't.
		{name: "the host's security index is stale, so the option is named", stale: []string{"host"}, used: amd64[0], ok: true, output: "run this script again with --use-host-package-sources"},
		{name: "--use-host-package-sources when the host's sources fail", hostOnly: true, failing: []string{"host"}, output: "apt could not resolve or download the Ubuntu packages from this host's own sources"},
		{name: "everything fails", failing: append([]string{"host"}, amd64...), output: "Neither this host's package sources nor any fallback Ubuntu archive"},
		// A download that fails although every index refreshed, such as a package apt can't
		// resolve, would fail the same way from every archive.
		{name: "packages can't be resolved", downloadFails: true, output: "apt could not resolve or download the Ubuntu packages"},
		// A fallback whose indexes refresh may still fail to serve a package, as a mirror part way
		// through a sync can, so the next one is tried.
		{name: "no fallback serves the packages", failing: []string{"host"}, downloadFails: true, output: "Neither this host's package sources nor any fallback Ubuntu archive"},
		// Every version in range comes from a current, verified index, so the host's own sources
		// lacking one is no fault of theirs that another archive could put right.
		{name: "the host's sources have only an nftables below the floor", old: []string{"host"}, output: "No nftables version at or above 1.0.9-1ubuntu0.1 and below 1.0.10~ is available from these package sources."},
		{name: "the host's sources have only a later upstream nftables", newer: []string{"host"}, output: "No nftables version at or above 1.0.9-1ubuntu0.1 and below 1.0.10~ is available from these package sources."},
		// A fallback without a version in range, as one part way through a sync can be, is passed over.
		{name: "the first archive has only an nftables below the floor", failing: []string{"host"}, old: []string{amd64[0]}, used: amd64[1], ok: true, output: "No nftables version at or above 1.0.9-1ubuntu0.1 and below 1.0.10~"},
		{name: "no archive has an nftables in range", failing: []string{"host"}, newer: amd64, output: "No nftables version at or above 1.0.9-1ubuntu0.1 and below 1.0.10~"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, saved := filepath.Join(dir, "bin"), filepath.Join(dir, "saved")
			for _, d := range []string{bin, saved} {
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"apt-get", "apt-cache"} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(fakeAptGet), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			keyring := filepath.Join(dir, "ubuntu-archive-keyring.gpg")
			if err := os.WriteFile(keyring, []byte("key"), 0o600); err != nil {
				t.Fatal(err)
			}
			lists := filepath.Join(dir, "lists")
			if err := os.MkdirAll(filepath.Join(lists, "partial"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"host_InRelease", "lock"} {
				if err := os.WriteFile(filepath.Join(lists, name), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			log := filepath.Join(dir, "log")
			harness := strings.Join([]string{
				"set -euo pipefail",
				// Production runs Ubuntu 24.04's bash 5.2; bash before 4.4 can't expand an empty array under set -u.
				"((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404)) || exit 77",
				// Production runs GNU date, which reads the dates in release files.
				"date --date @0 >/dev/null 2>&1 || exit 77",
				// dpkg itself orders package versions.
				"command -v dpkg >/dev/null || exit 77",
				die, apt,
				// Without root, apt's own user can't be given its directories, and macOS has no timeout.
				`install() { local a=(); while (($#)); do case $1 in -o|-g) shift 2 ;; *) a+=("$1"); shift ;; esac; done; command install "${a[@]}"; }`,
				`command -v timeout >/dev/null || timeout() { shift 3; "$@"; }`,
				"VERSION_CODENAME=noble VERSION_ID=24.04",
				"fallback_archives=(" + archives[0][1] + ")",
				"ubuntu_keyring=" + keyring,
				"host_lists=" + lists,
				`trap 'rm -rf ${apt_root:+"$apt_root"}' EXIT`,
				"host_sources_only=" + map[bool]string{true: "true", false: "false"}[test.hostOnly],
				`apt_packages=(/tmp/docker.deb "$ubuntu_nftables")`,
				`apt_download "${apt_packages[@]}"`,
				install[1],
			}, "\n")
			flag := func(set bool) string {
				if set {
					return "1"
				}
				return ""
			}
			cmd := exec.Command("bash", "-c", harness)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "LOG="+log, "SAVED="+saved, "FAILING="+strings.Join(test.failing, " "), "PARTIAL="+strings.Join(test.partial, " "), "SUBSTITUTED="+strings.Join(test.substituted, " "), "STALE="+strings.Join(test.stale, " "), "PREPOCKET="+strings.Join(test.prePocket, " "), "DEAD="+strings.Join(test.dead, " "), "OLD="+strings.Join(test.old, " "), "NEWER="+strings.Join(test.newer, " "), "EXTRAS="+strings.Join(test.extras, " "), "DOWNLOAD_FAILS="+flag(test.downloadFails), "NOTHING_NEEDED="+flag(test.nothingNeeded))
			out, err := cmd.CombinedOutput()
			if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 77 {
				t.Skip("needs bash 4.4 or later, GNU date and dpkg, as production has")
			}
			if test.absent != "" && bytes.Contains(out, []byte(test.absent)) {
				t.Fatalf("output names %q:\n%s", test.absent, out)
			}
			if (err == nil) != test.ok || !bytes.Contains(out, []byte(test.output)) {
				t.Fatalf("apt_download ok=%v, want %v and %q:\n%s", err == nil, test.ok, test.output, out)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
			var tried []string
			for _, call := range calls {
				source, rest, _ := strings.Cut(call, " ")
				seeded, args, _ := strings.Cut(rest, " ")
				// apt refuses an index older than one it has, so the host's sources start from its lists.
				if (seeded == "seeded") != (source == "host") {
					t.Errorf("a call with %s lists: %s", seeded, call)
				}
				if strings.HasSuffix(args, " update") {
					if !strings.Contains(args, "-o APT::Update::Error-Mode=any update") {
						t.Errorf("an update that ignores failed indexes: %s", call)
					}
					tried = append(tried, source)
				}
				// Downloads go to the private cache, so they take no dpkg lock, and a busy dpkg can't
				// pass for a failed source.
				if strings.Contains(args, " --download-only ") && !strings.Contains(args, "-o Debug::NoLocking=1 install ") {
					t.Errorf("a download that takes dpkg's lock: %s", call)
				}
				// Every call keeps its package lists and downloads out of the host's own.
				if !strings.Contains(args, "-o Dir::State::Lists=/tmp/astilba-bootstrap-apt.") || !strings.Contains(args, "-o Dir::Cache=/tmp/astilba-bootstrap-apt.") {
					t.Errorf("a call that uses the host's package lists or cache: %s", call)
				}
			}
			// The host's sources come first, then the pinned archives in order, each only after the one before failed.
			want := []string{"host"}
			if test.nothingNeeded {
				want = nil
			} else if !test.hostOnly && (test.used != "" || !test.ok && len(test.failing) > 0) {
				for _, archive := range amd64 {
					want = append(want, archive)
					if archive == test.used {
						break
					}
				}
			}
			if !slices.Equal(tried, want) {
				t.Fatalf("tried %q, want %q:\n%s", tried, want, out)
			}
			if !test.ok {
				return
			}
			// The newest nftables in range is downloaded and then installed by that exact version,
			// not a later upstream release, a source package or whatever apt would otherwise prefer.
			const chosen = " --yes --no-remove --no-install-recommends /tmp/docker.deb nftables=1.0.9-1ubuntu0.2"
			last := calls[len(calls)-1]
			if source, _, _ := strings.Cut(last, " "); source != cmp.Or(test.used, "host") || !strings.HasSuffix(last, " install"+chosen) {
				t.Fatalf("installed with %q, want nftables=1.0.9-1ubuntu0.2 from the sources the download used (%q)", last, test.used)
			}
			if !test.nothingNeeded {
				if download := calls[len(calls)-2]; !strings.HasSuffix(download, " install --download-only"+chosen) {
					t.Fatalf("downloaded with %q, want the version the install uses", download)
				}
			}
			if test.used == "" {
				if bytes.Contains(out, []byte("Trying")) {
					t.Fatalf("a fallback was announced although the host's sources worked:\n%s", out)
				}
				return
			}
			if !bytes.Contains(out, []byte("Ubuntu packages for this run come from "+test.used+".")) {
				t.Fatalf("the archive used is not named:\n%s", out)
			}
			sources, err := os.ReadFile(filepath.Join(saved, regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(test.used, "_")))
			if err != nil {
				t.Fatal(err)
			}
			// apt checks a fallback against Ubuntu's archive key alone, however this host's apt
			// configuration relaxes checks.
			fields := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(string(sources)), "\n") {
				key, value, _ := strings.Cut(line, ": ")
				fields[key] = value
			}
			wantFields := map[string]string{"Types": "deb", "URIs": test.used, "Suites": "noble noble-updates noble-security", "Components": "main", "Signed-By": keyring, "Allow-Insecure": "no", "Allow-Weak": "no", "Allow-Downgrade-To-Insecure": "no", "Check-Date": "yes", "Check-Valid-Until": "yes"}
			if !maps.Equal(fields, wantFields) {
				t.Errorf("fallback sources:\n%s", sources)
			}
		})
	}
}

// --use-host-package-sources turns off a safeguard, so only the operator's own command line may
// set it, never anything management serves.
func TestBootstrapHostSourcesOnlyComesFromTheCommandLine(t *testing.T) {
	sets := regexp.MustCompile(`(?m)^.*host_sources_only=true.*$`).FindAllString(string(Bootstrap()), -1)
	if len(sets) != 1 || strings.TrimSpace(sets[0]) != "--use-host-package-sources) host_sources_only=true; shift ;;" {
		t.Fatalf("host_sources_only is set by %q, not only by its command-line option", sets)
	}
}

// Every host script chooses its Ubuntu package versions with apt_resolve: the served scripts carry
// it inline, so an operator inspects a single file, and the CI-only script reads it from beside it.
func TestUbuntuPackagesComeFromVersionRanges(t *testing.T) {
	ci, err := os.ReadFile("network-test-tools.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(ci, []byte(`source "$(dirname -- "${BASH_SOURCE[0]}")/ubuntu-packages.sh"`)) {
		t.Error("network-test-tools.sh doesn't read ubuntu-packages.sh")
	}
	for name, script := range map[string][]byte{"bootstrap.sh.tmpl": Bootstrap(), "network-tools.sh": NetworkPreparation(), "network-test-tools.sh": ci} {
		if bytes.Contains(script, []byte("__ASTILBA_")) {
			t.Errorf("%s has a placeholder left", name)
		}
		if name != "network-test-tools.sh" && !bytes.Contains(script, []byte(strings.TrimSpace(ubuntuPackages))) {
			t.Errorf("%s doesn't carry ubuntu-packages.sh inline", name)
		}
		// An exact version breaks when Ubuntu's updates pocket moves on, as nftables' did on 1 December 2026.
		for _, line := range regexp.MustCompile(`(?m)^.*apt-get .*install .*$`).FindAllString(string(script), -1) {
			if !strings.HasSuffix(line, `"${apt_resolved[@]}"`) && !strings.HasSuffix(line, `"${apt_resolved[@]}"; }`) {
				t.Errorf("%s installs other than the versions apt_resolve chose: %s", name, line)
			}
		}
	}
	if !bytes.Contains(NetworkPreparation(), []byte(`apt_resolve "$ubuntu_wireguard_tools" "$ubuntu_nftables" ||`)) || !bytes.Contains(ci, []byte(`apt_resolve "$ubuntu_wireguard_tools" "$ubuntu_nftables"`)) {
		t.Error("the network scripts no longer choose WireGuard's and nftables' versions")
	}
}

// apt_resolve takes the newest version apt lists from a source within each package's range,
// ordered by dpkg, and names the range when there is none.
func TestAptResolveChoosesTheNewestVersionInRange(t *testing.T) {
	const missing = "No nftables version at or above 1.0.9-1ubuntu0.1 and below 1.0.10~ is available from these package sources.\n"
	line := func(name, version, index string) string {
		return "  " + name + " | " + version + " | http://archive.ubuntu.com/ubuntu " + index + "\n"
	}
	updates, release := "noble-updates/main amd64 Packages", "noble/main amd64 Packages"
	for _, test := range []struct {
		name    string
		args    string
		madison string
		want    string // The arguments apt_resolve chose, one per line, or the error it printed.
		ok      bool
	}{
		// dpkg puts 0.10 after 0.2, although it sorts first as text.
		{name: "a newer version in range", args: `"$ubuntu_nftables"`, madison: line("nftables", "1.0.9-1ubuntu0.2", updates) + line("nftables", "1.0.9-1ubuntu0.10", updates) + line("nftables", "1.0.9-1build1", release), want: "nftables=1.0.9-1ubuntu0.10\n", ok: true},
		{name: "the floor itself", args: `"$ubuntu_nftables"`, madison: line("nftables", "1.0.9-1ubuntu0.1", updates), want: "nftables=1.0.9-1ubuntu0.1\n", ok: true},
		{name: "only below the floor", args: `"$ubuntu_nftables"`, madison: line("nftables", "1.0.9-1build1", release) + line("nftables", "1.0.9-1ubuntu0.1~", updates), want: missing},
		// A later upstream release, its pre-release, or an epoch that outranks every version, isn't taken.
		{name: "only a later upstream release", args: `"$ubuntu_nftables"`, madison: line("nftables", "1.0.10-1", updates) + line("nftables", "1.0.10~rc1-1", updates) + line("nftables", "1:1.0.9-1ubuntu0.2", updates), want: missing},
		{name: "a later upstream release beside one in range", args: `"$ubuntu_nftables"`, madison: line("nftables", "1.1.0-1", "noble-backports/main amd64 Packages") + line("nftables", "1.0.9-1ubuntu0.2", updates), want: "nftables=1.0.9-1ubuntu0.2\n", ok: true},
		// A source package's version, and another package's, aren't nftables binaries.
		{name: "only a source package or another package in range", args: `"$ubuntu_nftables"`, madison: line("nftables", "1.0.9-1ubuntu0.3", "noble-updates/main Sources") + line("libnftables1", "1.0.9-1ubuntu0.3", updates), want: missing},
		{name: "nothing listed", args: `"$ubuntu_nftables"`, want: missing},
		{name: "WireGuard and nftables, with a local package passed through", args: `/tmp/docker.deb "$ubuntu_wireguard_tools" "$ubuntu_nftables"`, madison: line("wireguard-tools", "1.0.20210914-1ubuntu4", release) + line("wireguard-tools", "1.0.20210914-1ubuntu5", updates) + line("wireguard-tools", "1.0.20250521-1", "noble-backports/main amd64 Packages") + line("nftables", "1.0.9-1ubuntu0.2", updates), want: "/tmp/docker.deb\nwireguard-tools=1.0.20210914-1ubuntu5\nnftables=1.0.9-1ubuntu0.2\n", ok: true},
		{name: "WireGuard below its floor", args: `"$ubuntu_wireguard_tools"`, madison: line("wireguard-tools", "1.0.20210914-1ubuntu3", release), want: "No wireguard-tools version at or above 1.0.20210914-1ubuntu4 and below 1.0.20210915~ is available from these package sources.\n"},
		{name: "madison fails", args: `"$ubuntu_nftables"`, madison: "fail"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			fake := "#!/usr/bin/env bash\n[[ $1 == madison && $MADISON != fail ]] || exit 100\nprintf '%s' \"$MADISON\"\n"
			if err := os.WriteFile(filepath.Join(bin, "apt-cache"), []byte(fake), 0o700); err != nil {
				t.Fatal(err)
			}
			harness := strings.Join([]string{
				"set -euo pipefail",
				"((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404)) || exit 77",
				"command -v dpkg >/dev/null || exit 77",
				"apt_options=()",
				ubuntuPackages,
				"apt_resolve " + test.args,
				`printf '%s\n' "${apt_resolved[@]}"`,
			}, "\n")
			cmd := exec.Command("bash", "-c", harness)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "MADISON="+test.madison)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 77 {
				t.Skip("needs bash 4.4 or later and dpkg, as production has")
			}
			got := stdout.String()
			if !test.ok {
				got = stderr.String()
			}
			if (err == nil) != test.ok || got != test.want {
				t.Fatalf("apt_resolve ok=%v, want %v, printed %q, want %q; stderr %q", err == nil, test.ok, got, test.want, stderr.String())
			}
		})
	}
}
