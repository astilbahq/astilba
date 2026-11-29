package agent

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// nativeUpgradeLocaleRefusals checks, from the preflight's helper, that the upgrade refuses what
// the new cluster, which target's initdb makes, would give another encoding, locale or setting
// (PLAT-602, PLAT-614, PLAT-615). It leaves source's template1 and postgres as initdb made them,
// but for their comments and oids. image is source's release, and s the upgrade of source.
func nativeUpgradeLocaleRefusals(t *testing.T, e *Engine, helper pgClient, source string, a domain.Application, s upgradeState, target domain.PostgresRelease, image string) {
	t.Helper()
	ctx := context.Background()
	refusal := "an encoding, locale or setting other than what PostgreSQL " + target.Name() + "'s initdb gives the new cluster requires a separate recipe: "
	var err error
	// A superuser can drop template1 or postgres and create it again from template0, with
	// initdb's flags, owner, grants and connection limit, in another encoding or locale,
	// which the new cluster wouldn't keep (PLAT-602). Created again as initdb made it, it's
	// accepted, and then the attributes left out are what differ.
	recreate := func(database, options string) {
		t.Helper()
		statements := []string{"DROP DATABASE " + database + " WITH (FORCE)", "CREATE DATABASE " + database + " TEMPLATE template0 " + options}
		if database == "template1" {
			statements = []string{"ALTER DATABASE template1 IS_TEMPLATE false", statements[0], statements[1] + " IS_TEMPLATE true", "REVOKE TEMPORARY ON DATABASE template1 FROM PUBLIC"}
		}
		for _, statement := range statements {
			if _, err = e.pgQuery(ctx, pgClient{container: source}, a, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	for _, database := range []struct{ name, called string }{{"template1", "template1"}, {"postgres", "the postgres maintenance database"}} {
		recreate(database.name, "")
		if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err != nil {
			t.Fatalf("%s created again from template0 as initdb made it was refused: %v", database.name, err)
		}
		for _, variant := range []struct{ options, differs string }{
			{"ENCODING 'LATIN1' LOCALE 'C'", "(encoding, LC_COLLATE, LC_CTYPE)"},
			{"LC_COLLATE 'C'", "(LC_COLLATE)"},
			{"LOCALE_PROVIDER icu ICU_LOCALE 'en-US'", "(locale provider, ICU or builtin locale)"},
			{"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8'", "(locale provider, ICU or builtin locale)"},
			{"LOCALE_PROVIDER icu ICU_LOCALE 'en-US' ICU_RULES '&a < b'", "(locale provider, ICU or builtin locale, ICU rules)"},
		} {
			recreate(database.name, variant.options)
			if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err == nil || err.Error() != refusal+database.called+" "+variant.differs {
				t.Fatalf("%s created again with %s wasn't refused by name: %v", database.name, variant.options, err)
			}
		}
		recreate(database.name, "")
	}
	// A superuser's ALTER SYSTEM is refused before the server reloads it, whatever the setting, since
	// the isolated source, a fresh start, would read it only once the writers have stopped, and the
	// new cluster wouldn't keep it (PLAT-615, PLAT-635). So is a text search configuration outside
	// pg_catalog, which the preflight's sessions can't find and pg_file_settings so reads as not
	// applicable, but a fresh start takes. So is a setting postgresql.conf adds, before a reload
	// and after, and one the server takes from it with a value the new cluster's initdb doesn't
	// write. Settings ALTER SYSTEM reset and postgresql.conf as initdb wrote it are accepted again.
	altered := refusal + "settings ALTER SYSTEM or an included file sets "
	public := pgClient{container: source, env: []string{"PGOPTIONS=-c search_path=public,pg_catalog"}}
	raw, err := e.pgQuery(ctx, pgClient{container: source}, a, "SHOW config_file")
	if err != nil {
		t.Fatal(err)
	}
	conf := strings.TrimSpace(string(raw))
	edit := func(script string, args ...string) {
		t.Helper()
		if err := e.containerExec(ctx, pgClient{container: source}, io.Discard, append([]string{"sh", "-c", script, "sh", conf}, args...)...); err != nil {
			t.Fatalf("%s: %v", script, err)
		}
	}
	// Both keep the file's inode, so its owner and mode stay as initdb made them.
	appendLine, dropLine := `printf '%s\n' "$2" >> "$1"`, `kept=$(sed '$d' "$1") && printf '%s\n' "$kept" > "$1"`
	for _, step := range []struct {
		sql, file, line, want string
		as                    pgClient
		reload                bool
	}{
		{sql: "ALTER SYSTEM SET lc_monetary = 'C'", want: altered + "(lc_monetary)"},
		{sql: "ALTER SYSTEM RESET lc_monetary"},
		{sql: "CREATE TEXT SEARCH CONFIGURATION public.searched (COPY = pg_catalog.english)", as: public},
		{sql: "ALTER SYSTEM SET default_text_search_config = 'searched'", want: altered + "(default_text_search_config)", as: public},
		{sql: "ALTER SYSTEM RESET default_text_search_config", as: public},
		{sql: "DROP TEXT SEARCH CONFIGURATION public.searched", as: public},
		{sql: "ALTER SYSTEM SET search_path = 'app, public'", want: altered + "(search_path)"},
		{sql: "ALTER SYSTEM RESET search_path"},
		{sql: "ALTER SYSTEM SET statement_timeout = '1h'", want: altered + "(statement_timeout)", reload: true},
		// Reset but not yet reloaded, the server still holds it from postgresql.auto.conf.
		{sql: "ALTER SYSTEM RESET ALL", want: altered + "(statement_timeout)"},
		{reload: true},
		{file: appendLine, line: "statement_timeout = '1h'", want: refusal + "the server's settings (statement_timeout)"},
		{want: refusal + "the server's settings (statement_timeout)", reload: true},
		{file: dropLine, reload: true},
		{file: appendLine, line: "log_timezone = 'Europe/London'", want: refusal + "the server's settings (log_timezone)", reload: true},
		{file: dropLine, reload: true},
	} {
		as := step.as
		if as.container == "" {
			as = pgClient{container: source}
		}
		if step.sql != "" {
			if _, err = e.pgQuery(ctx, as, a, step.sql); err != nil {
				t.Fatalf("%s: %v", step.sql, err)
			}
		}
		if step.file != "" {
			edit(step.file, step.line)
		}
		if step.reload {
			if _, err = e.pgQuery(ctx, as, a, "SELECT pg_reload_conf()"); err != nil {
				t.Fatal(err)
			}
		}
		// The server takes a reload a moment after it's asked to.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			err = e.upgradeDatabaseChecks(ctx, helper, a, target)
			if step.want == "" && err == nil || step.want != "" && err != nil && err.Error() == step.want || !step.reload || time.Now().After(deadline) {
				break
			}
		}
		if step.want == "" && err != nil || step.want != "" && (err == nil || err.Error() != step.want) {
			t.Fatalf("after %q%s, reloaded %t: %v", step.sql, step.line, step.reload, err)
		}
	}
	// Clusters of their own, before the owner model, for what the source must keep: the
	// application's database made again in another encoding, template0, which can be dropped
	// once it isn't a template but never made again under oid 4, and the variables a database
	// from before the owner model keeps, which reach its initdb (PLAT-614, PLAT-615).
	t.Run("legacy_cluster_locale", func(t *testing.T) {
		start := func(variables ...string) pgClient {
			t.Helper()
			created, err := e.Docker.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: image, Env: append([]string{"POSTGRES_USER=app", "POSTGRES_DB=app", "POSTGRES_PASSWORD=locale-fixture-password"}, variables...), Labels: visualLabels(s.Command.Plan.Source, uuid.New())}, HostConfig: &container.HostConfig{NetworkMode: "none"}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = e.Docker.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
			})
			if _, err = e.Docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
				t.Fatal(err)
			}
			return pgClient{container: created.ID}
		}
		// They start together, so their initdbs overlap.
		cluster, lang, monetary := start(), start("LANG=C.UTF-8"), start("LC_MONETARY=C", "TZ=Europe/London")
		for _, c := range []pgClient{cluster, lang, monetary} {
			if err := e.waitPostgresStartup(ctx, c.container, "app", "app"); err != nil {
				t.Fatal(err)
			}
		}
		legacy := a
		legacyPG := *a.Postgres
		legacyPG.Username, legacyPG.Database, legacyPG.Roles = "app", "app", ""
		legacy.Postgres = &legacyPG
		maintenance := legacy
		maintenancePG := legacyPG
		maintenancePG.Database = "postgres"
		maintenance.Postgres = &maintenancePG
		// The preflight itself refuses the variables' clusters, from a helper in each one's
		// namespace, before any writer stops.
		preflight := func(c pgClient) error {
			t.Helper()
			bounded, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			state := s
			state.Command.Plan.ID = uuid.New()
			_, err := e.upgradePreflight(bounded, state, c.container, legacy)
			return err
		}
		mismatch := " (LC_COLLATE, LC_CTYPE)"
		if err := preflight(lang); err == nil || err.Error() != refusal+"the application database"+mismatch+"; the postgres maintenance database"+mismatch+"; the server's settings (lc_messages, lc_monetary, lc_numeric, lc_time); template0"+mismatch+"; template1"+mismatch {
			t.Fatalf("a cluster made with LANG=C.UTF-8 wasn't refused at preflight by name: %v", err)
		}
		if err := preflight(monetary); err == nil || err.Error() != refusal+"the server's settings (TimeZone, lc_monetary, log_timezone)" {
			t.Fatalf("a cluster made with LC_MONETARY=C and TZ=Europe/London wasn't refused at preflight by name: %v", err)
		}
		if err := preflight(cluster); err != nil {
			t.Fatal("a cluster as initdb made it was refused:", err)
		}
		// A superuser's ALTER SYSTEM, which the new cluster wouldn't keep, is refused at preflight
		// whatever the setting, here the search_path the application's SQL resolves names by
		// (PLAT-635).
		for _, statement := range []string{"ALTER SYSTEM SET search_path = 'app, public'", "SELECT pg_reload_conf()"} {
			if _, err = e.pgQuery(ctx, cluster, legacy, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		if err := preflight(cluster); err == nil || err.Error() != refusal+"settings ALTER SYSTEM or an included file sets (search_path)" {
			t.Fatalf("a cluster whose search_path ALTER SYSTEM set wasn't refused at preflight by name: %v", err)
		}
		for _, statement := range []string{"ALTER SYSTEM RESET search_path", "SELECT pg_reload_conf()"} {
			if _, err = e.pgQuery(ctx, cluster, legacy, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err == nil || time.Now().After(deadline) {
				break
			}
		}
		if err != nil {
			t.Fatal("a cluster whose ALTER SYSTEM was reset and reloaded was refused:", err)
		}
		// A superuser's change to pg_hba.conf or pg_ident.conf, which the new cluster wouldn't
		// keep, is refused at preflight before the server reloads it, whichever file it's in; a
		// comment isn't a rule. Put back, the files are accepted again (PLAT-648).
		authentication := "client authentication rules other than what PostgreSQL " + target.Name() + "'s image gives the new cluster require a separate recipe: "
		reapply := ". The new cluster keeps only the image's rules, which ask every network client for a password, and its database user can't change them: put back the rules the image wrote and reload the server with SELECT pg_reload_conf() before upgrading"
		// Each file's path and what initdb wrote there.
		type authenticationFile struct {
			path    string
			written []byte
		}
		var hbaFile, identFile authenticationFile
		for _, file := range []struct {
			setting string
			read    *authenticationFile
		}{{"hba_file", &hbaFile}, {"ident_file", &identFile}} {
			raw, err := e.pgQuery(ctx, cluster, legacy, "SHOW "+file.setting)
			if err != nil {
				t.Fatal(err)
			}
			file.read.path = strings.TrimSpace(string(raw))
			if file.read.written, err = e.dataOutput(ctx, cluster, "cat", file.read.path); err != nil {
				t.Fatal(err)
			}
		}
		// Writing in place keeps the file's inode, so its owner and mode stay as initdb made them.
		write := func(path string, content []byte) {
			t.Helper()
			if err := e.containerExec(ctx, cluster, io.Discard, "sh", "-c", `printf '%s' "$2" > "$1"`, "sh", path, string(content)); err != nil {
				t.Fatal(err)
			}
		}
		write(hbaFile.path, append([]byte("host all all 192.0.2.0/24 reject\n"), hbaFile.written...))
		if err := preflight(cluster); err == nil || err.Error() != authentication+"pg_hba.conf"+reapply {
			t.Fatalf("a cluster whose pg_hba.conf rejects a network wasn't refused at preflight by name: %v", err)
		}
		write(identFile.path, append(slices.Clone(identFile.written), "fixture alice app\n"...))
		if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err == nil || err.Error() != authentication+"pg_hba.conf and pg_ident.conf"+reapply {
			t.Fatalf("a cluster whose pg_hba.conf and pg_ident.conf changed wasn't refused by name: %v", err)
		}
		// The image's last rule with its keywords quoted, which name a database and a host called
		// all, reads in pg_hba_file_rules as the image's own (PLAT-648).
		write(hbaFile.path, []byte(strings.Replace(string(hbaFile.written), "\nhost all all all scram-sha-256", "\nhost \"all\" all \"all\" scram-sha-256", 1)))
		if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err == nil || err.Error() != authentication+"pg_hba.conf and pg_ident.conf"+reapply {
			t.Fatalf("a cluster whose pg_hba.conf quotes the image's keywords wasn't refused by name: %v", err)
		}
		write(hbaFile.path, append(slices.Clone(hbaFile.written), "# a \"quoted\" comment\n"...))
		if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err == nil || err.Error() != authentication+"pg_ident.conf"+reapply {
			t.Fatalf("a cluster whose pg_ident.conf maps a user wasn't refused by name: %v", err)
		}
		write(identFile.path, identFile.written)
		if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err != nil {
			t.Fatal("a cluster whose authentication files were put back, but for a comment with quotes, was refused:", err)
		}
		for _, statement := range []string{"DROP DATABASE app WITH (FORCE)", "CREATE DATABASE app TEMPLATE template0 ENCODING 'LATIN1' LOCALE 'C'"} {
			if _, err = e.pgQuery(ctx, cluster, maintenance, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err == nil || err.Error() != refusal+"the application database (encoding, LC_COLLATE, LC_CTYPE)" {
			t.Fatalf("the application's database made again in LATIN1 wasn't refused by name: %v", err)
		}
		for _, statement := range []string{"ALTER DATABASE template0 IS_TEMPLATE false", "DROP DATABASE template0"} {
			if _, err = e.pgQuery(ctx, cluster, maintenance, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		if err = e.upgradeDatabaseChecks(ctx, cluster, legacy, target); err == nil || err.Error() != "a cluster without template0 requires a separate recipe" {
			t.Fatalf("a cluster without template0 wasn't refused for it: %v", err)
		}
	})
}
