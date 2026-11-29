package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/moby/moby/client"
)

// upgradeDatabaseChecks refuses a source database the supported upgrade can't move into a cluster
// target makes.
func (e *Engine) upgradeDatabaseChecks(ctx context.Context, db pgClient, a domain.Application, target domain.PostgresRelease) error {
	for _, check := range []struct{ sql, want, message string }{
		// template0 is always oid 4, which the checks below hold to what initdb gives it. A
		// superuser can drop it once it isn't a template, and nothing can make it again.
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_database WHERE oid = 4", "1", "a cluster without template0 requires a separate recipe"},
		// By name: a database its owner marked as a template is still one the upgrade would lose.
		// template0 is always oid 4, so another database a superuser names template0 is one too.
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_database WHERE oid <> 4 AND datname NOT IN (current_database(),'postgres','template1')", "0", "additional databases require a separate recipe"},
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_tablespace WHERE spcname NOT IN ('pg_default','pg_global')", "0", "custom tablespaces are unsupported"},
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_prepared_xacts", "0", "prepared transactions are unsupported"},
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_replication_slots", "0", "replication slots are unsupported"},
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_subscription", "0", "subscriptions are unsupported"},
		// The upgrade restores the database into a cluster initdb made, so the maintenance database,
		// template1 and template0, always oid 4, must hold only what initdb gives them. Before the
		// owner model the database user is a superuser and can change any of them, template0 too
		// once it opens it, and close it again.
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM pg_db_role_setting WHERE setdatabase=0 OR setdatabase IN (SELECT oid FROM pg_database WHERE oid = 4 OR datname IN (current_database(),'postgres','template1'))", "0", "database or role settings require a separate recipe"},
		// The database user owns the database; the bootstrap superuser, the database user too
		// before the owner model, owns the others. The maintenance database isn't a template and
		// accepts connections, template1 is a template that accepts them, and template0 is one
		// that doesn't, under its own name. Each keeps the grants it starts with: the default,
		// and for the templates initdb's, which takes TEMPORARY from PUBLIC. An ACL that only
		// spells those out, as a restore's grant and revoke leaves one, is no custom privilege.
		// inline-sql: reads a managed database's catalog, not the platform database.
		{"SELECT count(*) FROM (SELECT d.*, coalesce(datacl, acldefault('d',datdba)) AS acl, CASE WHEN oid = 4 OR datname='template1' THEN ARRAY[makeaclitem(0,datdba,'CONNECT',false), makeaclitem(datdba,datdba,'CREATE,TEMPORARY,CONNECT',false)] ELSE acldefault('d',datdba) END AS initial FROM pg_database d WHERE oid = 4 OR datname IN (current_database(),'postgres','template1')) d WHERE NOT (acl @> initial AND acl <@ initial) OR datconnlimit<>-1 OR datdba<>CASE WHEN datname=current_database() THEN (SELECT oid FROM pg_roles WHERE rolname=" + quoteLiteral(a.Postgres.Username) + ") ELSE 10 END OR oid = 4 AND (datname<>'template0' OR NOT (datistemplate AND NOT datallowconn)) OR datname='template1' AND NOT (datistemplate AND datallowconn) OR datname='postgres' AND datname<>current_database() AND (datistemplate OR NOT datallowconn) OR shobj_description(oid,'pg_database') IS NOT NULL AND shobj_description(oid,'pg_database') IS DISTINCT FROM CASE WHEN oid = 4 THEN 'unmodifiable empty database' WHEN datname='postgres' THEN 'default administrative connection database' WHEN datname='template1' THEN 'default template for new databases' END", "0", "custom database privileges, ownership, comments or limits require a separate recipe"},
	} {
		raw, err := e.pgQuery(ctx, db, a, check.sql)
		if err != nil || strings.TrimSpace(string(raw)) != check.want {
			return errors.New(check.message)
		}
	}
	if err := e.upgradeLocaleCheck(ctx, db, a, target); err != nil {
		return err
	}
	if err := e.upgradeAuthenticationCheck(ctx, db, a, target); err != nil {
		return err
	}
	for _, other := range []struct{ database, called string }{{"postgres", "the postgres maintenance database"}, {"template1", "template1"}} {
		database, called := other.database, other.called
		if a.Postgres.Database == database {
			continue
		}
		admin := a
		pg := *a.Postgres
		pg.Database = database
		admin.Postgres = &pg
		raw, err := e.pgQuery(ctx, db, admin, "SELECT count(*) FROM pg_largeobject_metadata") // inline-sql: reads a managed database's catalog, not the platform database.
		if err != nil || strings.TrimSpace(string(raw)) != "0" {
			return errors.New(called + " contains large objects")
		}
		// The pinned dumper inventories every dumpable object class, including
		// collations and text-search objects; a catalog allowlist misses classes.
		inventory := &boundedOutput{limit: 65536, stopOnLimit: true}
		if err = e.containerExec(ctx, db, inventory, "sh", "-c", `set -o pipefail && pg_dump --no-password -U "$1" -d "$2" --schema-only -Fc | pg_restore --list`, "sh", pg.MaintenanceUser(), database); err != nil {
			return errors.New("cannot inventory " + called)
		}
		for _, line := range strings.Split(inventory.b.String(), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, ";") {
				return errors.New(called + " contains user objects")
			}
		}
		// The dump above leaves out PostgreSQL's own schemas, which a superuser can add to too, so
		// every catalog row with an OID initdb didn't give is counted, whatever its class. The
		// catalogs are listed from the catalog itself, so a release's new ones are counted as well.
		// Sessions' temporary tables don't count, and nor do temporary schemas themselves: any role
		// may make them in postgres, and the schemas stay once their sessions end.
		// inline-sql: reads a managed database's catalog, not the platform database.
		raw, err = e.pgQuery(ctx, db, admin, "SELECT string_agg(c.relname, ',' ORDER BY c.relname) FROM pg_class c WHERE c.relnamespace = 'pg_catalog'::regnamespace AND c.relkind = 'r' AND NOT c.relisshared AND EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'oid' AND NOT a.attisdropped)")
		if err != nil {
			return errors.New("cannot inventory " + called)
		}
		var rows []string
		for name := range strings.SplitSeq(strings.TrimSpace(string(raw)), ",") {
			if !catalogName.MatchString(name) {
				return errors.New("cannot inventory " + called)
			}
			// inline-sql: reads a managed database's catalog, not the platform database.
			rows = append(rows, "SELECT 'pg_catalog."+name+"'::regclass AS classid, oid FROM pg_catalog."+name+" WHERE oid >= 16384")
		}
		// inline-sql: reads a managed database's catalog, not the platform database.
		raw, err = e.pgQuery(ctx, db, admin, uncountedSQL+"SELECT count(*) FROM ("+strings.Join(rows, " UNION ALL ")+") o WHERE (o.classid, o.oid) NOT IN (SELECT classid, objid FROM uncounted)")
		if err != nil || strings.TrimSpace(string(raw)) != "0" {
			// Each object named can be dropped: its own parts, which can't, go with it.
			// inline-sql: reads a managed database's catalog, not the platform database.
			raw, err = e.pgQuery(ctx, db, admin, uncountedSQL+"SELECT coalesce(json_agg(pg_catalog.pg_describe_object(d.classid, d.objid, 0)), '[]') FROM pg_catalog.pg_depend d JOIN pg_catalog.pg_namespace n ON d.refclassid = 'pg_catalog.pg_namespace'::regclass AND d.refobjid = n.oid WHERE n.nspname ~ '^pg_(toast_)?temp_[0-9]+$' AND (d.classid, d.objid) NOT IN (SELECT classid, objid FROM uncounted) AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend i WHERE i.classid = d.classid AND i.objid = d.objid AND i.deptype = 'i')")
			var leftovers []string
			if err != nil || json.Unmarshal(raw, &leftovers) != nil {
				leftovers = nil
			}
			return errors.New(userObjectsNote(called, leftovers))
		}
	}
	return nil
}

// localeKeys names, by the key upgradeLocaleSQL gives it, each database whose encoding and locale
// the upgrade's new cluster sets, and the server's settings it sets: those whose values differ from
// what it gives (settings), and those set from postgresql.auto.conf, which ALTER SYSTEM writes, or
// from a file postgresql.conf includes (altered).
var localeKeys = map[string]string{"template0": "template0", "application": "the application database", "postgres": "the postgres maintenance database", "template1": "template1", "settings": "the server's settings", "altered": "settings ALTER SYSTEM or an included file sets"}

// settingsRoom bounds, in bytes, each list of settings a refusal names, so that with the databases'
// parts it fits the 900 bytes an upgrade's note keeps of its error.
const settingsRoom = 130

// upgradeLocaleSQL lists, one per line as key:properties, the databases of localeKeys whose
// encoding or locale differs from what the target release's initdb gives the upgrade's new cluster,
// and, under the keys settings and altered, the server's settings it wouldn't keep. A source's
// initdb takes the encoding, locale and the settings of Settings from its variables, which a
// database from before the owner model can have, such as LANG, LC_COLLATE or LC_MONETARY: its every
// database and its postgresql.conf then differ from the new cluster. Before the owner model the
// database user is a superuser, too, and can change template0's row or, with
// allow_system_table_mods, make it again under oid 4, drop template1 or postgres and create it
// again from template0 in another encoding or locale, or do the same to the application's database
// from another one. The restore's verification refuses the application's database differing, but
// only after downtime, and the rest it can't see.
//
// The superuser can also change any setting of the server with ALTER SYSTEM, which writes
// postgresql.auto.conf, or by editing postgresql.conf, as search_path, statement_timeout or
// shared_preload_libraries, and the new cluster has only the postgresql.conf initdb writes
// (PostgresInitdb.File). So, as settings, the query lists each setting of Settings whose value
// differs, which no option the agent's sessions set touches, so a session reads the server's own;
// each setting the server takes from postgresql.conf with a value File doesn't give it; and each
// postgresql.conf names that File doesn't, even before the server reloads it. As altered, it lists
// every setting a file other than postgresql.conf sets, whatever its value and even before the
// server reloads it, and every one the server still holds from such a file: the isolated source, a
// fresh start, reads the files after the writers stop. The options the agent's sessions set, such as
// search_path, hide the server's own value, so one the server took from a file whose line has since
// gone without a reload isn't seen; the old server drops it too when it next starts. The checks
// before it refuse per-database and per-role settings. A value postgresql.conf changes before a
// reload isn't compared: the file holds it as written, such as 'iso, mdy' for DateStyle, and only
// the superuser can rewrite the file. The columns are PostgreSQL 17's and 18's, the majors an
// upgrade starts from or reaches. datcollversion is left out: it records the collation library's
// version, which a new cluster records afresh. The values are the agent's own, quoted all the same.
func upgradeLocaleSQL(target domain.PostgresInitdb) string {
	locale := "NULL"
	if target.Locale != "" {
		locale = quoteLiteral(target.Locale)
	}
	values := func(pairs [][2]string) string {
		rows := make([]string, 0, len(pairs))
		for _, setting := range pairs {
			rows = append(rows, "("+quoteLiteral(setting[0])+", "+quoteLiteral(setting[1])+")")
		}
		return "(VALUES " + strings.Join(rows, ", ") + ")"
	}
	file := values(target.File())
	// inline-sql: reads a managed database's catalog, not the platform database.
	return `SELECT key || ':' || what FROM (SELECT CASE WHEN d.oid = 4 THEN 'template0' WHEN d.datname = pg_catalog.current_database() THEN 'application' ELSE d.datname END AS key, pg_catalog.concat_ws(',',
	CASE WHEN pg_catalog.pg_encoding_to_char(d.encoding) <> ` + quoteLiteral(target.Encoding) + ` THEN 'encoding' END,
	CASE WHEN d.datlocprovider::text <> ` + quoteLiteral(target.LocaleProvider) + ` THEN 'locale provider' END,
	CASE WHEN d.datcollate <> ` + quoteLiteral(target.Collate) + ` THEN 'LC_COLLATE' END,
	CASE WHEN d.datctype <> ` + quoteLiteral(target.Ctype) + ` THEN 'LC_CTYPE' END,
	CASE WHEN d.datlocale IS DISTINCT FROM ` + locale + ` THEN 'ICU or builtin locale' END,
	CASE WHEN d.daticurules IS NOT NULL THEN 'ICU rules' END) AS what
FROM pg_catalog.pg_database d
WHERE d.oid = 4 OR d.datname IN (pg_catalog.current_database(), 'postgres', 'template1')
UNION ALL SELECT 'settings', pg_catalog.string_agg(DISTINCT c.name, ',') FROM (
	SELECT t.name FROM ` + values(target.Settings()) + ` AS t(name, setting) LEFT JOIN pg_catalog.pg_settings s ON s.name = t.name
	WHERE s.setting IS DISTINCT FROM t.setting
	UNION ALL SELECT s.name FROM pg_catalog.pg_settings s LEFT JOIN ` + file + ` AS w(name, setting) ON pg_catalog.lower(w.name) = pg_catalog.lower(s.name)
	WHERE s.source = 'configuration file' AND s.sourcefile = pg_catalog.current_setting('config_file') AND s.setting IS DISTINCT FROM w.setting
	UNION ALL SELECT COALESCE(s.name, f.name) FROM pg_catalog.pg_file_settings f LEFT JOIN pg_catalog.pg_settings s ON pg_catalog.lower(s.name) = pg_catalog.lower(f.name)
	WHERE f.sourcefile = pg_catalog.current_setting('config_file') AND NOT EXISTS (SELECT 1 FROM ` + file + ` AS w(name, setting) WHERE pg_catalog.lower(w.name) = pg_catalog.lower(f.name))) c
UNION ALL SELECT 'altered', pg_catalog.string_agg(DISTINCT a.name, ',') FROM (
	SELECT COALESCE(s.name, f.name) AS name FROM pg_catalog.pg_file_settings f LEFT JOIN pg_catalog.pg_settings s ON pg_catalog.lower(s.name) = pg_catalog.lower(f.name)
	WHERE f.sourcefile IS DISTINCT FROM pg_catalog.current_setting('config_file')
	UNION ALL SELECT s.name FROM pg_catalog.pg_settings s WHERE s.source = 'configuration file' AND s.sourcefile IS DISTINCT FROM pg_catalog.current_setting('config_file')) a) AS differ
WHERE what <> ''
ORDER BY key COLLATE "C"`
}

// upgradeLocaleCheck refuses an upgrade whose new cluster, which target's initdb makes, would
// silently give the application's database, postgres, template1 or template0 another encoding or
// locale, so that databases made from them afterwards would differ too, or would give the server
// another setting, or lose one ALTER SYSTEM made, which can change how values read, such as money,
// dates and messages, or how the application's SQL runs, such as search_path or statement_timeout.
// It names each database and what differs, and each setting, never a value.
func (e *Engine) upgradeLocaleCheck(ctx context.Context, db pgClient, a domain.Application, target domain.PostgresRelease) error {
	raw, err := e.pgQuery(ctx, db, a, upgradeLocaleSQL(target.Initdb))
	if err != nil {
		return errors.New("cannot read the databases' encodings and locales")
	}
	var differ []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		key, what, _ := strings.Cut(line, ":")
		called, known := localeKeys[key]
		if !known || what == "" {
			return errors.New("cannot read the databases' encodings and locales")
		}
		if key == "settings" || key == "altered" {
			// The names come from the source's files, so they are escaped and bounded.
			differ = append(differ, called+" ("+listSome(unqualified(strings.Split(what, ",")), settingsRoom)+")")
			continue
		}
		differ = append(differ, called+" ("+strings.ReplaceAll(what, ",", ", ")+")")
	}
	if len(differ) > 0 {
		return errors.New("an encoding, locale or setting other than what PostgreSQL " + target.Name() + "'s initdb gives the new cluster requires a separate recipe: " + strings.Join(differ, "; "))
	}
	return nil
}

// clientAuthenticationSQL reads, as one JSON object, the pg_hba.conf and pg_ident.conf the server
// would read now and the rules it would parse from them, which only a superuser can see. The views
// parse the files afresh, so an edit counts before the server reloads it, as it would for the
// isolated source, a fresh start; a file one of them includes is read with it, and a line PostgreSQL
// can't parse comes with its error. The keys are the fields' names, which the decoder matches
// exactly.
// inline-sql: reads a managed database's catalog, not the platform database.
const clientAuthenticationSQL = `SELECT pg_catalog.json_build_object(
	'HBAFile', pg_catalog.current_setting('hba_file'), 'IdentFile', pg_catalog.current_setting('ident_file'),
	'HBAText', pg_catalog.pg_read_file(pg_catalog.current_setting('hba_file')), 'IdentText', pg_catalog.pg_read_file(pg_catalog.current_setting('ident_file')),
	'HBA', (SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('Type', COALESCE(type, ''), 'Database', COALESCE(database::text, ''), 'User', COALESCE(user_name::text, ''), 'Address', COALESCE(address, ''), 'Netmask', COALESCE(netmask, ''), 'Method', COALESCE(auth_method, ''), 'Options', COALESCE(options::text, ''), 'File', COALESCE(file_name, ''), 'Error', COALESCE(error, '')) ORDER BY rule_number NULLS LAST, file_name, line_number), '[]') FROM pg_catalog.pg_hba_file_rules),
	'Ident', (SELECT COALESCE(pg_catalog.json_agg(pg_catalog.json_build_object('Map', COALESCE(map_name, ''), 'System', COALESCE(sys_name, ''), 'User', COALESCE(pg_username, ''), 'File', COALESCE(file_name, ''), 'Error', COALESCE(error, '')) ORDER BY map_number NULLS LAST, file_name, line_number), '[]') FROM pg_catalog.pg_ident_file_mappings))`

// clientAuthentication is what clientAuthenticationSQL reads.
type clientAuthentication struct {
	HBAFile, IdentFile, HBAText, IdentText string
	HBA                                    []struct {
		domain.PostgresHBARule `json:",inline"`
		File, Error            string
	}
	Ident []struct {
		domain.PostgresIdentMap `json:",inline"`
		File, Error             string
	}
}

// readClientAuthentication reads the server's client authentication rules, as the superuser a
// maintains the database as, and names each file whose rules aren't want's. The views drop a
// token's quotes, so a quoted "all", a database, user or host named all, reads as the keyword all;
// and they show what an included file or one a rule names with @ holds without saying so. So a
// file with a quoted token or an @ outside its comments, one that includes another, or one with a
// line PostgreSQL can't parse is named too: the image writes none of those.
func (e *Engine) readClientAuthentication(ctx context.Context, db pgClient, a domain.Application, want domain.PostgresInitdb) ([]string, error) {
	raw, err := e.pgQuery(ctx, db, a, clientAuthenticationSQL)
	var read clientAuthentication
	if err != nil || json.Unmarshal(raw, &read) != nil {
		return nil, errors.New("cannot read the client authentication rules")
	}
	var differ []string
	hba := make([]domain.PostgresHBARule, len(read.HBA))
	plain := plainAuthenticationFile(read.HBAText)
	for i, rule := range read.HBA {
		plain = plain && rule.Error == "" && rule.File == read.HBAFile
		hba[i] = rule.PostgresHBARule
	}
	if !plain || !slices.Equal(hba, want.HBA) {
		differ = append(differ, "pg_hba.conf")
	}
	ident := make([]domain.PostgresIdentMap, len(read.Ident))
	plain = plainAuthenticationFile(read.IdentText)
	for i, m := range read.Ident {
		plain = plain && m.Error == "" && m.File == read.IdentFile
		ident[i] = m.PostgresIdentMap
	}
	if !plain || !slices.Equal(ident, want.Ident) {
		differ = append(differ, "pg_ident.conf")
	}
	return differ, nil
}

// plainAuthenticationFile is whether an authentication file has no double quote and no @ outside
// its comments, which begin at a # outside quotes and end with the line.
func plainAuthenticationFile(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if strings.ContainsAny(line, "\"@") {
			return false
		}
	}
	return true
}

// upgradeAuthenticationCheck refuses an upgrade whose new cluster would silently replace the
// source's client authentication rules with the ones target's image writes. Before the owner model
// the database user is a superuser and can change pg_hba.conf and pg_ident.conf, such as to reject
// a network or require a stronger method for a user. The new cluster is in the owner model, where
// the restore holds these files to the image's and the database user can't change them, so the
// rules can't be made again afterwards. Nor can they come along: a rule the superuser of old wrote
// that trusts a network would let it in as the new cluster's superuser, which has no password. The
// refusal names each file.
func (e *Engine) upgradeAuthenticationCheck(ctx context.Context, db pgClient, a domain.Application, target domain.PostgresRelease) error {
	differ, err := e.readClientAuthentication(ctx, db, a, target.Initdb)
	if err != nil {
		return err
	}
	if len(differ) > 0 {
		return errors.New("client authentication rules other than what PostgreSQL " + target.Name() + "'s image gives the new cluster require a separate recipe: " + strings.Join(differ, " and ") + ". The new cluster keeps only the image's rules, which ask every network client for a password, and its database user can't change them: put back the rules the image wrote and reload the server with SELECT pg_reload_conf() before upgrading")
	}
	return nil
}

// The bytes userObjectsNote's list of leftovers takes at most. With the note's own words it fits
// the 900 bytes an upgrade's note keeps of its error.
const leftoversRoom = 400

// userObjectsNote refuses a maintenance database holding user objects. It names, by kind and
// qualified name but never content, those in temporary schemas: a connected session's temporary
// functions and types are there, and so are those of a session that ended without cleaning up,
// as when the server crashes, which stay until a later session given the same schema uses
// temporary objects.
func userObjectsNote(called string, leftovers []string) string {
	if len(leftovers) == 0 {
		return called + " contains user objects"
	}
	return called + " contains user objects, among them " + listSome(unqualified(leftovers), leftoversRoom) + " in temporary schemas, held by a connected session or left by one that ended uncleanly; end the session or drop them before upgrading"
}

// catalogName is a PostgreSQL system catalog's name, put into a query only once it matches.
var catalogName = regexp.MustCompile(`^pg_[a-z_]+$`)

// uncountedSQL names, as uncounted(classid, objid), the temporary relations, the parts dropped
// with them (row types, indexes, sequences, defaults, constraints, rules and the like) and the
// temporary schemas. Only automatic and internal dependencies whose dependent is a whole object are
// followed, so a permanent object that merely uses a temporary one still counts, as does whatever
// else a temporary schema holds. PostgreSQL reserves the pg_ prefix, so only a superuser can name a schema like those.
// inline-sql: reads a managed database's catalog, not the platform database.
const uncountedSQL = `WITH RECURSIVE temporary(classid, objid) AS (
	SELECT 'pg_catalog.pg_class'::regclass, oid FROM pg_catalog.pg_class WHERE relpersistence = 't'
	UNION SELECT d.classid, d.objid FROM pg_catalog.pg_depend d JOIN temporary ON d.refclassid = temporary.classid AND d.refobjid = temporary.objid WHERE d.objsubid = 0 AND d.deptype IN ('a', 'i')
), uncounted(classid, objid) AS (
	SELECT classid, objid FROM temporary
	UNION ALL SELECT 'pg_catalog.pg_namespace'::regclass, oid FROM pg_catalog.pg_namespace WHERE nspname ~ '^pg_(toast_)?temp_[0-9]+$'
) `

func (e *Engine) knownUpgradeWriters(ctx context.Context, db pgClient, a domain.Application, p deployment.Plan) error {
	allowed := map[string]bool{}
	for _, app := range p.Specification.Applications {
		for _, instance := range p.InstanceIDs(app.ID) {
			v, err := e.Docker.ContainerInspect(ctx, deployment.UnitName(instance), client.ContainerInspectOptions{})
			if err != nil {
				return err
			}
			if !visualOwned(v.Container.Config.Labels, p) || v.Container.Config.Labels[labelResource] != app.ID.String() {
				return errors.New("writer ownership changed")
			}
			if v.Container.NetworkSettings != nil {
				for _, n := range v.Container.NetworkSettings.Networks {
					allowed[n.IPAddress.String()] = true
					allowed[n.GlobalIPv6Address.String()] = true
				}
			}
		}
	}
	delete(allowed, "")
	raw, err := e.pgQuery(ctx, db, a, "SELECT coalesce(json_agg(host(client_addr)),'[]') FROM pg_stat_activity WHERE backend_type='client backend' AND pid<>pg_backend_pid()") // inline-sql: reads a managed database's catalog, not the platform database.
	var clients []*string
	if err != nil || json.Unmarshal(raw, &clients) != nil {
		return errors.New("cannot identify database writers")
	}
	for _, ip := range clients {
		if ip == nil || !allowed[*ip] {
			return errors.New("disconnect external or unknown database clients before upgrading")
		}
	}
	return nil
}

// upgradePreflight checks the live source database from a helper in its network namespace, so
// nothing runs in the source and removing the helper ends whatever a stopped check left running.
// The helper runs the source's own PostgreSQL 17 release, which the host already has: PostgreSQL 18
// is pulled only once the checks pass. It returns the database's size in bytes, as PostgreSQL
// prints it.
func (e *Engine) upgradePreflight(ctx context.Context, s upgradeState, source string, a domain.Application) ([]byte, error) {
	from, err := s.Command.Plan.SourceRelease()
	if err != nil {
		return nil, err
	}
	to, err := s.Command.Plan.TargetRelease()
	if err != nil {
		return nil, err
	}
	helper, err := e.postgresHelper(ctx, "astilba-upgrade-preflight-"+s.Command.Plan.ID.String(), upgradeHelperLabels(s, a, "upgrade-preflight-v1"), source, from.Image)
	if err != nil {
		return nil, err
	}
	defer e.removeHelper(helper)
	m := backup.Manifest{Roles: []backup.Role{}, Extensions: []string{}}
	if err = e.postgresManifest(ctx, helper, a, from.Image, &m); err != nil {
		return nil, err
	}
	// Unknown clients are refused first: what a connected session holds isn't what it leaves.
	if err = e.knownUpgradeWriters(ctx, helper, a, s.Command.Plan.Source); err != nil {
		return nil, err
	}
	e.point("upgrade-preflight-clients-checked")
	if err = e.upgradeDatabaseChecks(ctx, helper, a, to); err != nil {
		return nil, err
	}
	return e.pgQuery(ctx, helper, a, "SELECT pg_database_size(current_database())") // inline-sql: reads a managed database's catalog, not the platform database.
}

func upgradeHelperLabels(s upgradeState, a domain.Application, kind string) map[string]string {
	labels := visualLabels(s.Command.Plan.Source, a.ID)
	labels[labelKind] = kind
	labels["com.astilba.upgrade"] = s.Command.Plan.ID.String()
	return labels
}

func (e *Engine) upgradeDump(ctx context.Context, s upgradeState, source string, a domain.Application, stage string, m *backup.Manifest) error {
	target, err := s.Command.Plan.TargetRelease()
	if err != nil {
		return err
	}
	helper, err := e.postgresHelper(ctx, "astilba-upgrade-tools-"+s.Command.Plan.ID.String(), upgradeHelperLabels(s, a, "upgrade-tools-v1"), source, target.Image)
	if err != nil {
		return err
	}
	defer e.removeHelper(helper)
	dump, err := e.dumpSession(ctx, helper, a, m)
	if err != nil {
		return err
	}
	// pg_dump sets it for its flag below, whatever the session has.
	m.DumpSettings["quote_all_identifiers"] = "on"
	f, err := os.OpenFile(filepath.Join(stage, "data.dump"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = e.containerExec(ctx, dump, f, "pg_dump", "-U", a.Postgres.MaintenanceUser(), "-d", a.Postgres.Database, "-Fc", "-Z0", "--no-password", "--quote-all-identifiers")
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return checksumFile(filepath.Join(stage, "data.dump"), m)
}
