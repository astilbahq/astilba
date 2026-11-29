package execution

import (
	"errors"
	"strings"
	"testing"

	"github.com/astilbahq/astilba/services/platform/internal/domain"
)

// An agent that does not know a release is no fault of the configuration, and an agent update
// clears it, so a refused preview or automatic change says so rather than "invalid".
func TestRefusalNamesTheAgentUpdate(t *testing.T) {
	agent := &domain.Error{Code: "invalid_input", Message: "Update the agent on host-2 before running PostgreSQL 18.7 there: its agent does not know that release.", Fields: []string{postgresReleasesField}}
	if got := refusal(agent); got != agent.Message {
		t.Fatalf("refusal: %q", got)
	}
	if got := refusal(domain.Invalid("applications")); got != "the configuration would be invalid." {
		t.Fatalf("an invalid configuration: %q", got)
	}
	if refusal(errors.New("transient")) != "" {
		t.Fatal("a transient error was taken as a refusal")
	}
}

// PLAT-665. An agent from before the release list knows the exact images it shipped with. A later
// build of one of those versions is a different image to it, so it must be listed to be sent.
func TestFirstPinsAreKnownByImageNotVersion(t *testing.T) {
	for _, image := range firstPostgresPins {
		release, ok := domain.PostgresReleaseOf(image)
		if !ok || !knownToEveryAgent(release) {
			t.Fatalf("%s is not a known release every agent knows", image)
		}
	}
	first, _ := domain.PostgresReleaseOf(firstPostgresPins[1])
	rebuild := first
	rebuild.Image = "postgres:18.4-alpine3.23@sha256:" + strings.Repeat("0", 64)
	if first.Version != 180004 || knownToEveryAgent(rebuild) {
		t.Fatal("a later build of 18.4 was taken as known to an agent from before the release list")
	}
}
