package domain

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// withReleases runs a test against a release table with a retired release in each major, as a
// pin bump leaves it, without depending on which pins are current.
func withReleases(t *testing.T, releases []PostgresRelease) {
	t.Helper()
	saved := postgresReleases
	postgresReleases = releases
	t.Cleanup(func() { postgresReleases = saved })
}

var (
	pg1710 = PostgresRelease{Image: "postgres:17.10-alpine3.23@sha256:" + strings.Repeat("1", 64), Version: 170010, Line: "alpine3.23", Mount: "/var/lib/postgresql/data", DataDirectory: "/var/lib/postgresql/data"}
	pg1712 = PostgresRelease{Image: "postgres:17.12-alpine3.23@sha256:" + strings.Repeat("2", 64), Version: 170012, Line: "alpine3.23", Mount: "/var/lib/postgresql/data", DataDirectory: "/var/lib/postgresql/data"}
	pg184  = PostgresRelease{Image: "postgres:18.4-alpine3.23@sha256:" + strings.Repeat("3", 64), Version: 180004, Line: "alpine3.23", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker"}
	pg186  = PostgresRelease{Image: "postgres:18.6-alpine3.23@sha256:" + strings.Repeat("4", 64), Version: 180006, Line: "alpine3.23", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker"}
	pg187  = PostgresRelease{Image: "postgres:18.7-alpine3.23@sha256:" + strings.Repeat("5", 64), Version: 180007, Line: "alpine3.23", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker"}
	pg188  = PostgresRelease{Image: "postgres:18.8-alpine3.24@sha256:" + strings.Repeat("6", 64), Version: 180008, Line: "alpine3.24", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker"}
)

// The table is what every check reads, so a wrong row strands data. Each row must name the
// version, line and layout its pinned tag says, a major's rows must run oldest first, so its
// last is current, and the exported pins must be current.
func TestPostgresReleaseTableDescribesItsPins(t *testing.T) {
	pinned := regexp.MustCompile(`^postgres:([0-9]+)\.([0-9]+)-(alpine[0-9.]+)@sha256:[0-9a-f]{64}$`)
	seen, names := map[string]bool{}, map[string]bool{}
	newest, lines := map[int]int{}, map[int]string{}
	layout := map[int][2]string{17: {"/var/lib/postgresql/data", "/var/lib/postgresql/data"}, 18: {"/var/lib/postgresql", "/var/lib/postgresql/18/docker"}}
	for _, r := range PostgresReleases() {
		m := pinned.FindStringSubmatch(r.Image)
		if m == nil {
			t.Fatalf("%s is not a digest-pinned Alpine PostgreSQL image", r.Image)
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		if r.Version != major*10000+minor || r.Line != m[3] || r.VersionName() != m[1]+"."+m[2] {
			t.Errorf("%s: version %d, line %s and name %s differ from its tag", r.Image, r.Version, r.Line, r.VersionName())
		}
		if want, ok := layout[r.Major()]; !ok || r.Mount != want[0] || r.DataDirectory != want[1] {
			t.Errorf("%s: layout %s, %s differs from its major's", r.Image, r.Mount, r.DataDirectory)
		}
		if seen[r.Image] || names[r.Name()] {
			t.Errorf("%s is listed twice, or its name %s is", r.Image, r.Name())
		}
		if r.Version < newest[r.Major()] {
			t.Errorf("%s is listed after a newer release of its major", r.Image)
		}
		// A later build is a rebuild of the same tag, so it keeps the version's line.
		if line, ok := lines[r.Version]; ok && line != r.Line {
			t.Errorf("%s is a build of %s on another line", r.Image, r.VersionName())
		}
		seen[r.Image], names[r.Name()], newest[r.Major()], lines[r.Version] = true, true, r.Version, r.Line
		if got, ok := PostgresReleaseOf(r.Image); !ok || got.Image != r.Image || PostgresMount(r.Image) != r.Mount {
			t.Errorf("%s does not resolve to itself", r.Image)
		}
	}
	for major, image := range map[int]string{17: Postgres17Image, 18: PostgresImage} {
		current, ok := CurrentPostgres(major)
		if !ok || current.Image != image || current.Retired() {
			t.Errorf("the PostgreSQL %d pin %s is not its major's current release", major, image)
		}
	}
	if _, ok := PostgresReleaseOf(strings.Split(PostgresImage, "@")[0]); ok {
		t.Error("a tag without its digest named a release")
	}
}

func TestPostgresReleaseRules(t *testing.T) {
	withReleases(t, []PostgresRelease{pg1710, pg1712, pg184, pg186, pg187, pg188})
	if current, _ := CurrentPostgres(18); current.Image != pg188.Image || !pg184.Retired() || !pg187.Retired() || pg188.Retired() || pg1712.Retired() {
		t.Fatal("the newest release of a major is not the only current one")
	}
	for _, c := range []struct {
		name            string
		serving, source PostgresRelease
		restores, opens string
	}{
		{name: "same release", serving: pg184, source: pg184},
		{name: "later minor of the line", serving: pg187, source: pg184},
		{name: "later minor of another line", serving: pg188, source: pg184, opens: "sorting libraries differ"},
		{name: "earlier minor", serving: pg184, source: pg187, restores: "newer than the PostgreSQL 18.4", opens: "never moves to an earlier release"},
		{name: "older major", serving: pg187, source: pg1710, restores: "taken on PostgreSQL 17.10, and the database now runs PostgreSQL 18.7", opens: "cannot open data PostgreSQL 17.10 wrote"},
		{name: "newer major", serving: pg1712, source: pg184, restores: "restore it into a PostgreSQL 18 database", opens: "needs the supported upgrade"},
	} {
		check := func(rule string, err error, want string) {
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("%s, %s: got %v, want %q", c.name, rule, err, want)
			}
		}
		check("restore", c.serving.RestoresArchiveFrom(c.source), c.restores)
		check("open", c.serving.OpensDataFrom(c.source), c.opens)
	}
	if pg1710.UpgradesTo(pg184) != nil || pg1712.UpgradesTo(pg188) != nil || pg184.UpgradesTo(pg187) == nil || pg184.UpgradesTo(pg1712) == nil {
		t.Error("the upgrade is not exactly PostgreSQL 17 to 18")
	}
	// The advice follows PostgreSQL's releases, so moving 18.4 to 18.7 without pinning 18.6
	// still rebuilds what 18.6 named.
	reindex := func(from, to PostgresRelease) []int {
		var versions []int
		for _, query := range to.ReindexSince(from) {
			for _, advice := range postgresReindex {
				if advice.Query == query && advice.Version/10000 == to.Major() {
					versions = append(versions, advice.Version)
				}
			}
		}
		return versions
	}
	for _, c := range []struct {
		from, to PostgresRelease
		want     []int
	}{
		{pg184, pg187, []int{180006, 180007}},
		{pg186, pg187, []int{180007}},
		{pg187, pg188, nil},
		{pg187, pg187, nil},
		{pg1710, pg1712, []int{170011, 170012}},
		{pg1712, pg187, nil},
	} {
		if got := reindex(c.from, c.to); !slices.Equal(got, c.want) {
			t.Errorf("%s to %s rebuilds after %v, want %v", c.from.Name(), c.to.Name(), got, c.want)
		}
	}
}

// Stored drafts and frozen plans keep naming a retired release, so it stays valid. A draft may
// keep it for a database that runs it, but cannot start anything new on it.
func TestRetiredPostgresReleaseIsKeptButNeverChosen(t *testing.T) {
	withReleases(t, []PostgresRelease{pg1710, pg1712, pg184, pg187})
	database, volume, secret := uuid.New(), uuid.New(), uuid.New()
	spec := func(image string) Specification {
		return Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &image}, Postgres: &Postgres{Database: "app", Username: "app", PasswordSecretVersionID: secret}, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(image)}}}}}
	}
	for _, image := range []string{pg184.Image, pg187.Image, pg1710.Image} {
		if err := ValidateVisual(spec(image)); err != nil {
			t.Errorf("%s: %v", image, err)
		}
	}
	if ValidateVisual(spec("postgres:18.4-alpine3.23")) == nil {
		t.Error("an unpinned PostgreSQL image was accepted")
	}
	for _, c := range []struct {
		next, applied string
		refused       bool
	}{
		{next: pg187.Image},
		{next: pg184.Image, refused: true},
		{next: pg184.Image, applied: pg184.Image},
		{next: pg187.Image, applied: pg184.Image},
		{next: pg184.Image, applied: pg187.Image, refused: true},
		{next: pg1710.Image, applied: pg184.Image, refused: true},
	} {
		applied := Specification{}
		if c.applied != "" {
			applied = spec(c.applied)
		}
		if err := ValidateNewDraft(spec(c.next), applied); (err != nil) != c.refused {
			t.Errorf("%s over %q: %v", c.next, c.applied, err)
		}
	}
}

// PLAT-664. A pin bump retires a release a draft saved before it names. The draft stays stored, but
// a new database on that release is refused when it is planned, whether a later version or a later
// build retired it, while a database the applied specification runs on it may stay there.
func TestPinBumpRetiresAReleaseASavedDraftNames(t *testing.T) {
	database, volume, secret := uuid.New(), uuid.New(), uuid.New()
	spec := func(image string) Specification {
		return Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &image}, Postgres: &Postgres{Database: "app", Username: "app", PasswordSecretVersionID: secret}, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(image)}}}}}
	}
	rebuilt := pg187
	rebuilt.Image = "postgres:18.7-alpine3.23@sha256:" + strings.Repeat("7", 64)
	for _, c := range []struct {
		later   PostgresRelease
		retired string
	}{{later: rebuilt, retired: "PostgreSQL 18.7 (earlier build) is retired, so Database cannot start on it. Choose PostgreSQL 18.7 for it."}, {later: pg188, retired: "PostgreSQL 18.7 is retired, so Database cannot start on it. Choose PostgreSQL 18.8 for it."}} {
		withReleases(t, []PostgresRelease{pg184, pg187})
		draft := spec(pg187.Image)
		if err := ValidateNewDraft(draft, Specification{}); err != nil {
			t.Fatalf("a new database on the current release was refused: %v", err)
		}
		withReleases(t, []PostgresRelease{pg184, pg187, c.later})
		err := RefuseRetiredPostgres(draft, Specification{})
		var refused *Error
		if !errors.As(err, &refused) || refused.Message != c.retired || !slices.Equal(refused.Fields, []string{RetiredPostgresField}) {
			t.Errorf("after pinning %s, a new database on 18.7 was planned: %v", c.later.Image, err)
		}
		if err := RefuseRetiredPostgres(draft, spec(pg187.Image)); err != nil {
			t.Errorf("after pinning %s, a database already on 18.7 could not stay: %v", c.later.Image, err)
		}
		if err := RefuseRetiredPostgres(draft, spec(pg184.Image)); err == nil {
			t.Errorf("after pinning %s, a database on 18.4 moved to the retired 18.7", c.later.Image)
		}
		if err := RefuseRetiredPostgres(spec(c.later.Image), spec(pg187.Image)); err != nil {
			t.Errorf("a database on 18.7 could not move to %s: %v", c.later.Image, err)
		}
	}
}

// A preview's database is new storage, so it takes its major's current release.
func TestPreviewDatabaseStartsOnTheCurrentRelease(t *testing.T) {
	withReleases(t, []PostgresRelease{pg1710, pg1712, pg184, pg187})
	database, volume, secret := uuid.New(), uuid.New(), uuid.New()
	for _, c := range []struct{ template, want string }{{pg184.Image, pg187.Image}, {pg187.Image, pg187.Image}, {pg1710.Image, pg1712.Image}} {
		image := c.template
		template := Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &image}, Postgres: &Postgres{Database: "app", Username: "app", PasswordSecretVersionID: secret}, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(image)}}}}}
		ids := map[uuid.UUID]uuid.UUID{database: uuid.New(), volume: uuid.New()}
		preview, err := RemapPreview(template, ids, map[uuid.UUID]uuid.UUID{secret: uuid.New()}, func(uuid.UUID) string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		if got := *preview.Applications[0].Source.Image; got != c.want || *template.Applications[0].Source.Image != c.template {
			t.Errorf("a preview of a %s database runs %s, want %s", c.template, got, c.want)
		}
	}
}

// PLAT-664. A preview's database starts on the release current when the preview is created. If a
// pin bump retires it before the preview deploys, promotion moves the database to the current
// release; a database the preview already runs stays on its own.
func TestPreviewDatabaseMovesOffARetiredReleaseUntilItRuns(t *testing.T) {
	withReleases(t, []PostgresRelease{pg1710, pg1712, pg184, pg187})
	database, volume, secret := uuid.New(), uuid.New(), uuid.New()
	spec := func(image string) Specification {
		return Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &image}, Postgres: &Postgres{Database: "app", Username: "app", PasswordSecretVersionID: secret}, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(image)}}}}}
	}
	for _, c := range []struct {
		draft, applied, want string
	}{
		{draft: pg184.Image, want: pg187.Image},
		{draft: pg1710.Image, want: pg1712.Image},
		{draft: pg184.Image, applied: pg184.Image, want: pg184.Image},
		{draft: pg184.Image, applied: pg187.Image, want: pg187.Image},
		{draft: pg187.Image, want: pg187.Image},
	} {
		applied := Specification{}
		if c.applied != "" {
			applied = spec(c.applied)
		}
		next := spec(c.draft)
		RefreshPreviewDatabases(&next, applied)
		if got := *next.Applications[0].Source.Image; got != c.want || RefuseRetiredPostgres(next, applied) != nil {
			t.Errorf("a preview database on %s over %q is promoted on %s, want %s", c.draft, c.applied, got, c.want)
		}
	}
}

// PLAT-481. Pinning an upstream rebuild of a version adds a later build of it, which a new database
// runs. The earlier build is retired and named apart, but its data is the version's: either build
// opens the other's with no index rebuilt, and a backup from one restores in the other.
func TestPostgresRebuildRetiresTheEarlierBuild(t *testing.T) {
	rebuilt := pg187
	rebuilt.Image = "postgres:18.7-alpine3.23@sha256:" + strings.Repeat("7", 64)
	withReleases(t, []PostgresRelease{pg1710, pg1712, pg184, pg187, rebuilt})
	if current, _ := CurrentPostgres(18); current.Image != rebuilt.Image || !pg187.Retired() || rebuilt.Retired() || !pg184.Retired() {
		t.Fatal("the later build is not its major's only current release")
	}
	if pg187.Name() != "18.7 (earlier build)" || rebuilt.Name() != "18.7" || pg187.VersionName() != "18.7" || pg184.Name() != "18.4" {
		t.Errorf("the builds are named %q and %q", pg187.Name(), rebuilt.Name())
	}
	for _, c := range [][2]PostgresRelease{{rebuilt, pg187}, {pg187, rebuilt}} {
		serving, source := c[0], c[1]
		if err := serving.OpensDataFrom(source); err != nil {
			t.Errorf("%s does not open data %s wrote: %v", serving.Name(), source.Name(), err)
		}
		if err := serving.RestoresArchiveFrom(source); err != nil {
			t.Errorf("%s does not restore a backup %s took: %v", serving.Name(), source.Name(), err)
		}
		if queries := serving.ReindexSince(source); len(queries) != 0 {
			t.Errorf("%s rebuilds indexes after %s", serving.Name(), source.Name())
		}
	}
	if err := pg184.RestoresArchiveFrom(pg187); err == nil || !strings.Contains(err.Error(), "taken on PostgreSQL 18.7 (earlier build)") || !strings.Contains(err.Error(), "Update the database to PostgreSQL 18.7 or later") {
		t.Errorf("a backup from a newer build is refused with: %v", err)
	}
	// A rebuild on another line sorts with other libraries, whatever its version.
	otherLine := pg187
	otherLine.Image, otherLine.Line = "postgres:18.7-alpine3.24@sha256:"+strings.Repeat("8", 64), "alpine3.24"
	if err := otherLine.OpensDataFrom(pg187); err == nil || !strings.Contains(err.Error(), "sorting libraries differ") {
		t.Errorf("a build of another line opened the data: %v", err)
	}
	if FreshPostgresImage(pg187.Image) != rebuilt.Image {
		t.Error("new storage started on the earlier build")
	}
	database, volume, secret := uuid.New(), uuid.New(), uuid.New()
	spec := func(image string) Specification {
		return Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &image}, Postgres: &Postgres{Database: "app", Username: "app", PasswordSecretVersionID: secret}, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(image)}}}}}
	}
	for _, c := range []struct {
		next, applied string
		refused       bool
	}{
		{next: pg187.Image, refused: true},
		{next: pg187.Image, applied: pg187.Image},
		{next: rebuilt.Image, applied: pg187.Image},
		{next: pg187.Image, applied: rebuilt.Image, refused: true},
	} {
		applied := Specification{}
		if c.applied != "" {
			applied = spec(c.applied)
		}
		err := ValidateNewDraft(spec(c.next), applied)
		if (err != nil) != c.refused || err != nil && !strings.Contains(err.Error(), "PostgreSQL 18.7 (earlier build) is retired, so Database cannot start on it. Choose PostgreSQL 18.7 for it.") {
			t.Errorf("%s over %q: %v", c.next, c.applied, err)
		}
	}
	// A later version retires both builds, which keep their names.
	withReleases(t, []PostgresRelease{pg184, pg187, rebuilt, pg188})
	if !pg187.Retired() || !rebuilt.Retired() || pg187.Name() != "18.7 (earlier build)" || rebuilt.Name() != "18.7" {
		t.Error("a later version changed how the builds are retired or named")
	}
}

// A pin names one digest. The same tag rebuilt upstream is another image, which has not cleared the
// release-age cooldown, so nothing accepts it as a release until it is pinned on purpose.
func TestRebuiltTagIsNotARelease(t *testing.T) {
	tag, _, _ := strings.Cut(PostgresImage, "@")
	rebuilt := tag + "@sha256:" + strings.Repeat("0", 64)
	if _, ok := PostgresReleaseOf(rebuilt); ok {
		t.Fatal("a rebuilt tag was accepted as the pinned release")
	}
	database, volume := uuid.New(), uuid.New()
	spec := Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &rebuilt}, Postgres: &Postgres{Database: "app", Username: "app", PasswordSecretVersionID: uuid.New()}, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(PostgresImage)}}}}}
	if ValidateVisual(spec) == nil {
		t.Fatal("a managed database on a rebuilt tag was accepted")
	}
	if FreshPostgresImage(rebuilt) != rebuilt {
		t.Fatal("an unpinned image was moved to a release instead of refused")
	}
}

// PLAT-450. A database's role model is the owner model or the one from before it. In the owner
// model PostgreSQL keeps postgres for the cluster's superuser, pg_ for its predefined roles and
// the template databases for itself.
func TestPostgresRoleModel(t *testing.T) {
	spec := func(p Postgres) Specification {
		image := PostgresImage
		database, volume := uuid.New(), uuid.New()
		p.PasswordSecretVersionID = uuid.New()
		return Specification{Version: 1, Variables: []Variable{}, Volumes: []Volume{{ID: volume, Name: "Data"}}, Applications: []Application{{ID: database, Name: "Database", Kind: "postgres", Source: ApplicationSource{Kind: "image", Image: &image}, Postgres: &p, Mounts: []VolumeMount{{VolumeID: volume, Target: PostgresMount(image)}}}}}
	}
	for _, p := range []Postgres{
		{Database: "app", Username: "app", Roles: PostgresOwner},
		{Database: "postgres", Username: "app", Roles: PostgresOwner},
		{Database: "app", Username: "postgres"},
	} {
		if err := ValidateVisual(spec(p)); err != nil {
			t.Errorf("%+v refused: %v", p, err)
		}
	}
	for _, c := range []struct {
		p     Postgres
		field string
	}{
		{Postgres{Database: "app", Username: "app", Roles: "superuser"}, "applications.postgres.roles"},
		{Postgres{Database: "app", Username: "postgres", Roles: PostgresOwner}, "applications.postgres.username"},
		{Postgres{Database: "app", Username: "pg_app", Roles: PostgresOwner}, "applications.postgres.username"},
		{Postgres{Database: "template1", Username: "app", Roles: PostgresOwner}, "applications.postgres.database"},
		{Postgres{Database: "template0", Username: "app", Roles: PostgresOwner}, "applications.postgres.database"},
	} {
		var refused *Error
		if err := ValidateVisual(spec(c.p)); !errors.As(err, &refused) || !slices.Contains(refused.Fields, c.field) {
			t.Errorf("%+v: %v, want %s", c.p, err, c.field)
		}
	}
	if (Postgres{Username: "app"}).MaintenanceUser() != "app" || (Postgres{Username: "app", Roles: PostgresOwner}).MaintenanceUser() != "postgres" {
		t.Fatal("the maintenance user isn't the cluster's superuser")
	}
}
