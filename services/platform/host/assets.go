// Package host contains reviewable installation assets for supported hosts.
package host

import (
	_ "embed"
	"strings"
)

//go:embed bootstrap.sh.tmpl
var bootstrap string

//go:embed astilba-agent.service
var unit string

// ubuntuPackages chooses the versions of the Ubuntu packages the host scripts install. The
// scripts served to hosts carry it inline, so an operator inspects one file before running it.
//
//go:embed ubuntu-packages.sh
var ubuntuPackages string

func Bootstrap() []byte {
	return []byte(strings.NewReplacer("__ASTILBA_SYSTEMD_UNIT__", strings.TrimSpace(unit), "__ASTILBA_UBUNTU_PACKAGES__", strings.TrimSpace(ubuntuPackages)).Replace(bootstrap))
}

//go:embed network-tools.sh
var networkTools string

//go:embed astilba-network.service
var networkUnit string

func NetworkPreparation() []byte {
	return []byte(strings.NewReplacer("__ASTILBA_NETWORK_UNIT__", strings.TrimSpace(networkUnit), "__ASTILBA_UBUNTU_PACKAGES__", strings.TrimSpace(ubuntuPackages)).Replace(networkTools))
}

func NetworkService() []byte { return []byte(networkUnit) }

func AgentService() []byte { return []byte(unit) }
