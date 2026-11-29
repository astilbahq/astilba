package domain

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Postgres17Image and PostgresImage are the current pins of each supported major. A new
// managed database runs one of them.
const Postgres17Image = "postgres:17.12-alpine3.23@sha256:57a828ad76b719bbed499fc30f71754bbe37d78c8c4c990a1a2096380b8d7ca5"

const PostgresImage = "postgres:18.7-alpine3.23@sha256:339a86bf416979bb4d3d2e30a1f9e096e7302564faff4151b804cf53463059d5"

// PostgresRelease is one PostgreSQL image Astilba has pinned for managed databases.
//
// A pin bump adds a release and never removes one. Databases, backups, restore targets and
// upgrade plans name the exact image they were made with, so every release they can name
// stays known: an earlier release of a major is retired, not forgotten. The rules below say
// what a retired release's data may still do.
//
// Upstream sometimes rebuilds a tag from the same PostgreSQL sources, such as for a newer gosu or
// another architecture. Pinning that rebuild adds a release of the same version after the build
// it replaces, which is then an earlier build: retired like an earlier version, though its data
// is the same version's and opens as such.
type PostgresRelease struct {
	Image string
	// Version is the server's server_version_num, such as 180004 for 18.4.
	Version int
	// Line is the base image build the release comes from. Releases of one line share their
	// C library and ICU, so an index sorted by one sorts the same under the other.
	Line string
	// Mount is where the image expects its volume, and DataDirectory is the cluster in it.
	Mount         string
	DataDirectory string
	// Initdb is what the release gives a cluster the agent creates.
	Initdb PostgresInitdb
}

// PostgresInitdb is what a release's initdb gives a cluster the agent creates, which has only the
// image's own environment and no initdb arguments: the encoding and locale of each database it
// makes, the settings it writes to postgresql.conf from that environment that change what a client
// reads, the other settings it writes there, and the client authentication rules it and the image's
// entrypoint write. A cluster initdb made with other variables, such as LANG, LC_MONETARY or TZ, or
// one whose databases, settings or authentication rules a superuser changed later, differs from it. TestNativePostgresReleases checks each release's record against a cluster its image
// makes.
type PostgresInitdb struct {
	// Encoding is the encoding's name, such as UTF8.
	Encoding string
	// LocaleProvider is pg_database.datlocprovider: c for libc, i for ICU or b for builtin.
	LocaleProvider string
	// Collate and Ctype are LC_COLLATE and LC_CTYPE.
	Collate, Ctype string
	// Locale is the ICU or builtin locale, empty for libc, which has none. initdb sets no ICU rules.
	Locale string
	// The settings below are named by PostgreSQL in Settings. initdb sets lc_messages, lc_monetary,
	// lc_numeric and lc_time from the locale categories of its environment, DateStyle and
	// default_text_search_config from LC_TIME and LC_CTYPE, and TimeZone from TZ or the system's
	// zone. log_timezone, which only the server's log shows, is left out.
	Messages, Monetary, Numeric, Time, DateStyle, TextSearch, TimeZone string
	// Server is every other setting postgresql.conf gives a new cluster, as PostgreSQL name and
	// value pairs as pg_settings shows them: the ones initdb sizes or chooses for the host, such as
	// max_connections and shared_buffers, log_timezone, and listen_addresses, which the image's
	// sample file sets.
	Server [][2]string
	// HBA is the client authentication rules pg_hba.conf gives a new cluster, in order: what initdb
	// writes, then the line the image's entrypoint adds for network clients. None has a map
	// option, so the server reads no user name map from pg_ident.conf.
	HBA []PostgresHBARule
}

// PostgresHBARule is a pg_hba.conf rule as pg_hba_file_rules shows it, with arrays as PostgreSQL
// prints them and an absent value empty.
type PostgresHBARule struct {
	Type     string `json:"type"`
	Database string `json:"database"`
	User     string `json:"user"`
	Address  string `json:"address"`
	Netmask  string `json:"netmask"`
	Method   string `json:"method"`
	Options  string `json:"options"`
}

// Settings lists the record's postgresql.conf settings that change what a client reads, as
// PostgreSQL name, value pairs.
func (i PostgresInitdb) Settings() [][2]string {
	return [][2]string{{"lc_messages", i.Messages}, {"lc_monetary", i.Monetary}, {"lc_numeric", i.Numeric}, {"lc_time", i.Time}, {"DateStyle", i.DateStyle}, {"default_text_search_config", i.TextSearch}, {"TimeZone", i.TimeZone}}
}

// File lists every setting postgresql.conf gives a new cluster: Settings, then Server.
func (i PostgresInitdb) File() [][2]string {
	return append(i.Settings(), i.Server...)
}

// alpineInitdb is what the alpine3.23 images give a cluster: their LANG is en_US.utf8, and they set
// no other locale variable or TZ and have no system time zone. extra is what a major's initdb writes
// beyond the others', such as PostgreSQL 18's autovacuum_worker_slots. initdb, given no
// authentication method, trusts local and loopback clients, which only the agent's helpers in the
// database's network namespace are, and the entrypoint asks every other client for a password.
func alpineInitdb(extra ...[2]string) PostgresInitdb {
	server := [][2]string{{"listen_addresses", "*"}, {"max_connections", "100"}, {"shared_buffers", "16384"}, {"dynamic_shared_memory_type", "posix"}, {"max_wal_size", "1024"}, {"min_wal_size", "80"}, {"log_timezone", "UTC"}}
	var hba []PostgresHBARule
	for _, database := range []string{"{all}", "{replication}"} {
		hba = append(hba, PostgresHBARule{Type: "local", Database: database, User: "{all}", Method: "trust"},
			PostgresHBARule{Type: "host", Database: database, User: "{all}", Address: "127.0.0.1", Netmask: "255.255.255.255", Method: "trust"},
			PostgresHBARule{Type: "host", Database: database, User: "{all}", Address: "::1", Netmask: "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", Method: "trust"})
	}
	hba = append(hba, PostgresHBARule{Type: "host", Database: "{all}", User: "{all}", Address: "all", Method: "scram-sha-256"})
	return PostgresInitdb{Encoding: "UTF8", LocaleProvider: "c", Collate: "en_US.utf8", Ctype: "en_US.utf8", Messages: "en_US.utf8", Monetary: "en_US.utf8", Numeric: "en_US.utf8", Time: "en_US.utf8", DateStyle: "ISO, MDY", TextSearch: "pg_catalog.english", TimeZone: "UTC", Server: append(server, extra...), HBA: hba}
}

var alpine17Initdb, alpine18Initdb = alpineInitdb(), alpineInitdb([2]string{"autovacuum_worker_slots", "16"})

// postgresReindex lists, by the PostgreSQL release that fixed them, the indexes release notes say
// to rebuild after updating, because the fix does not repair entries already written. Each query
// returns index OIDs; the agent rebuilds them concurrently in every database. It follows
// PostgreSQL's releases rather than Astilba's pins, so an update that skips a release still
// rebuilds what that release named. Advice for indexes only suspected of damage, such as GIN
// after a VACUUM race, is left to the owner.
var postgresReindex = func() []reindexAdvice {
	advice := []reindexAdvice{
		// 17.11 and 18.6: contrib/btree_gist on float4/float8 that may hold NaN (and, in 18, on
		// bit/varbit, which sorted wrongly), and btree on contrib/ltree values with many labels.
		{Version: 170011, condition: gistOpclasses("gist_float4_ops", "gist_float8_ops") + " OR " + btreeType("ltree")},
		{Version: 180006, condition: gistOpclasses("gist_float4_ops", "gist_float8_ops", "gist_bit_ops", "gist_vbit_ops") + " OR " + btreeType("ltree")},
		// 17.12 and 18.7: btree on unbounded bpchar, which deduplicated equal values that differ
		// in trailing spaces, and contrib/pg_trgm's gist_trgm_ops, which could lose entries'
		// format flag.
		{Version: 170012, condition: unboundedBpchar + " OR " + gistOpclasses("gist_trgm_ops")},
		{Version: 180007, condition: unboundedBpchar + " OR " + gistOpclasses("gist_trgm_ops")},
	}
	for i := range advice {
		advice[i].Query = reindexIndexes(advice[i].condition)
	}
	return advice
}()

type reindexAdvice struct {
	Version   int
	Query     string
	condition string
}

// reindexIndexes selects valid indexes in the database's own schemas that REINDEX INDEX
// CONCURRENTLY can rebuild. An invalid index is left alone: it is either a leftover of an
// interrupted concurrent rebuild, which ReindexLeftovers drops, or the owner's own, and rebuilding
// it would make it valid. Temporary tables belong to their sessions, and an exclusion
// constraint's index cannot be rebuilt concurrently; ExclusionIndexes lists those for the owner.
func reindexIndexes(condition string) string {
	return reindexSelect + " AND NOT EXISTS (SELECT 1 FROM pg_constraint x WHERE x.conindid = c.oid AND x.contype = 'x') AND (" + condition + ")"
}

// inline-sql: runs in a managed customer database through psql, not in the platform database
const reindexSelect = "SELECT DISTINCT c.oid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am am ON am.oid = c.relam WHERE c.relkind = 'i' AND i.indisvalid AND c.relpersistence <> 't' AND c.relnamespace NOT IN ('pg_catalog'::regnamespace, 'pg_toast'::regnamespace, 'information_schema'::regnamespace)"

func gistOpclasses(names ...string) string {
	return "am.amname = 'gist' AND EXISTS (SELECT 1 FROM unnest(i.indclass) AS k(opclass) JOIN pg_opclass o ON o.oid = k.opclass WHERE o.opcname IN ('" + strings.Join(names, "', '") + "'))"
}

// indexColumnOf matches an index column whose type is, through any chain of domains and arrays,
// the named type. An index column keeps its table column's type, and a domain or an array uses
// the base type's comparison, so it shares the base type's defect. Each step keeps the type
// modifier it adds, so CHAR(n) behind a domain is still told apart.
func indexColumnOf(condition string) string {
	return "EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND EXISTS (WITH RECURSIVE r(oid, typmod) AS (SELECT a.atttypid, a.atttypmod UNION ALL SELECT CASE WHEN t.typbasetype <> 0 THEN t.typbasetype ELSE t.typelem END, CASE WHEN t.typbasetype <> 0 THEN t.typtypmod ELSE -1 END FROM r JOIN pg_type t ON t.oid = r.oid WHERE t.typbasetype <> 0 OR t.typcategory = 'A') SELECT 1 FROM r JOIN pg_type e ON e.oid = r.oid WHERE " + condition + "))"
}

// CHAR(n), which is not affected, has a type modifier on its column or on a domain over it.
var unboundedBpchar = "am.amname = 'btree' AND " + indexColumnOf("e.oid = 'bpchar'::regtype AND NOT EXISTS (SELECT 1 FROM r AS m WHERE m.typmod >= 0)")

// Extension types are matched by name, so the query runs where the extension is not installed.
func btreeType(name string) string {
	return "am.amname = 'btree' AND " + indexColumnOf("e.typname = '"+name+"'")
}

// ReindexLeftovers selects invalid indexes an interrupted REINDEX INDEX CONCURRENTLY left behind,
// which PostgreSQL names <index>_ccnew or <index>_ccold. They are still updated on every write.
// inline-sql: runs in a managed customer database through psql, not in the platform database
const ReindexLeftovers = "SELECT c.oid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE NOT i.indisvalid AND c.relpersistence <> 't' AND c.relname ~ '_cc(new|old)[0-9]*$' AND c.relnamespace NOT IN ('pg_catalog'::regnamespace, 'pg_toast'::regnamespace, 'information_schema'::regnamespace)"

// ExclusionIndexes returns, for the advice in queries, the indexes it skips because they back an
// exclusion constraint: rebuilding one blocks writes, so the owner chooses when.
func ExclusionIndexes(query string) string {
	for _, advice := range postgresReindex {
		if advice.Query == query {
			return reindexSelect + " AND EXISTS (SELECT 1 FROM pg_constraint x WHERE x.conindid = c.oid AND x.contype = 'x') AND (" + advice.condition + ")"
		}
	}
	return ""
}

// postgresReleases lists every pinned release, oldest first within each major: by version, then a
// version's builds in the order they were pinned.
var postgresReleases = []PostgresRelease{
	{Image: "postgres:17.10-alpine3.23@sha256:8189a1f6e40904781fc9e2612687877791d21679866db58b1de996b31fc312e4", Version: 170010, Line: "alpine3.23", Mount: "/var/lib/postgresql/data", DataDirectory: "/var/lib/postgresql/data", Initdb: alpine17Initdb},
	{Image: "postgres:17.12-alpine3.23@sha256:a7a82c6bf77e2a6414ea07c8709f8c51911bfb92cb6c49156d63ac2a8b8effbc", Version: 170012, Line: "alpine3.23", Mount: "/var/lib/postgresql/data", DataDirectory: "/var/lib/postgresql/data", Initdb: alpine17Initdb},
	{Image: Postgres17Image, Version: 170012, Line: "alpine3.23", Mount: "/var/lib/postgresql/data", DataDirectory: "/var/lib/postgresql/data", Initdb: alpine17Initdb},
	{Image: "postgres:18.4-alpine3.23@sha256:996d0920e4ff9df1fc19dacb904492f3c1ec0ec1cc338f0ad7123be7731c5f5e", Version: 180004, Line: "alpine3.23", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker", Initdb: alpine18Initdb},
	{Image: "postgres:18.7-alpine3.23@sha256:e6014245dccbc0f28b07dac8e3f793c94a18420f78690e9db547957514a524f1", Version: 180007, Line: "alpine3.23", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker", Initdb: alpine18Initdb},
	{Image: PostgresImage, Version: 180007, Line: "alpine3.23", Mount: "/var/lib/postgresql", DataDirectory: "/var/lib/postgresql/18/docker", Initdb: alpine18Initdb},
}

// PostgresReleases returns every known release, oldest first within each major, as
// postgresReleases lists them.
func PostgresReleases() []PostgresRelease { return slices.Clone(postgresReleases) }

// PostgresReleaseOf returns the release an exact pinned image reference names.
func PostgresReleaseOf(image string) (PostgresRelease, bool) {
	for _, r := range postgresReleases {
		if r.Image == image {
			return r, true
		}
	}
	return PostgresRelease{}, false
}

// CurrentPostgres returns the release a new database of the major runs: the latest build of its
// newest version, which postgresReleases lists last.
func CurrentPostgres(major int) (PostgresRelease, bool) {
	var current PostgresRelease
	for _, r := range postgresReleases {
		if r.Major() == major && r.Version >= current.Version {
			current = r
		}
	}
	return current, current.Image != ""
}

func (r PostgresRelease) Major() int { return r.Version / 10000 }

// Name is the release people read: its version, such as "18.4", or "18.7 (earlier build)" for a
// build a later pin of the same version replaced.
func (r PostgresRelease) Name() string {
	if r.rebuilt() {
		return r.VersionName() + " (earlier build)"
	}
	return r.VersionName()
}

// VersionName is the PostgreSQL version the release runs, such as "18.4", whichever its build.
func (r PostgresRelease) VersionName() string {
	return fmt.Sprintf("%d.%d", r.Major(), r.Version%10000)
}

// rebuilt reports whether a later pin rebuilt the release's version.
func (r PostgresRelease) rebuilt() bool {
	i := slices.IndexFunc(postgresReleases, func(p PostgresRelease) bool { return p.Image == r.Image })
	return i >= 0 && slices.ContainsFunc(postgresReleases[i+1:], func(p PostgresRelease) bool { return p.Version == r.Version })
}

// Retired reports whether another release of the same major replaces this one: a newer version,
// or a later build of its own. Data made by a retired release stays usable, but nothing new
// starts on it.
func (r PostgresRelease) Retired() bool {
	current, _ := CurrentPostgres(r.Major())
	return current.Image != r.Image
}

// RestoresArchiveFrom says whether a logical archive dumped from the source release can be
// restored by this release's pg_restore into a fresh data directory. pg_restore reads archives
// from its own major's earlier minors, and a fresh restore rebuilds every index, so the line
// does not matter. Another major needs the supported upgrade, not a restore.
func (r PostgresRelease) RestoresArchiveFrom(source PostgresRelease) error {
	if source.Major() != r.Major() {
		return fmt.Errorf("this backup was taken on PostgreSQL %s, and the database now runs PostgreSQL %s. A backup restores only into the major version that made it; restore it into a PostgreSQL %d database instead", source.Name(), r.Name(), source.Major())
	}
	if source.Version > r.Version {
		return fmt.Errorf("this backup was taken on PostgreSQL %s, which is newer than the PostgreSQL %s the database runs. Update the database to PostgreSQL %s or later before restoring it", source.Name(), r.Name(), source.VersionName())
	}
	return nil
}

// OpensDataFrom says whether this release may serve a data directory the source release wrote,
// either by replacing it in place or by opening a restore target it filled. PostgreSQL keeps one
// on-disk format within a major, and the same line keeps index order. A release never moves
// backwards, so a minor's fixes and checks are not undone. Builds of one version on one line run
// the same server and sorting libraries, so each opens the others' data; which build a database
// may move to is the rule for retired releases, not for data.
func (r PostgresRelease) OpensDataFrom(source PostgresRelease) error {
	switch {
	case source.Major() != r.Major():
		return r.MajorChange(source.Name())
	case source.Line != r.Line:
		return fmt.Errorf("PostgreSQL %s (%s) cannot open data PostgreSQL %s (%s) wrote in place, because their sorting libraries differ. Restore a backup into new storage instead", r.Name(), r.Line, source.Name(), source.Line)
	case source.Version > r.Version:
		return fmt.Errorf("PostgreSQL %s cannot replace PostgreSQL %s: a database never moves to an earlier release", r.Name(), source.Name())
	}
	return nil
}

// MajorChange is why this release cannot open data the source wrote, a release or, where only that
// is known, a major of another major version.
func (r PostgresRelease) MajorChange(source string) error {
	return fmt.Errorf("PostgreSQL %s cannot open data PostgreSQL %s wrote. Changing the major version needs the supported upgrade or new storage", r.Name(), source)
}

// ReindexSince returns the reindex queries a data directory written by the source release needs
// before this release serves it, oldest first.
func (r PostgresRelease) ReindexSince(source PostgresRelease) []string {
	var out []string
	for _, advice := range postgresReindex {
		if advice.Version/10000 == r.Major() && source.Major() == r.Major() && advice.Version > source.Version && advice.Version <= r.Version {
			out = append(out, advice.Query)
		}
	}
	return out
}

// UpgradesTo says whether the supported logical upgrade moves a database from this release to the
// target. It is the one cross-major path, from any PostgreSQL 17 release to a current PostgreSQL 18.
func (r PostgresRelease) UpgradesTo(target PostgresRelease) error {
	if r.Major() != 17 || target.Major() != 18 {
		return fmt.Errorf("only PostgreSQL 17 upgrades to PostgreSQL 18, not %s to %s", r.Name(), target.Name())
	}
	return nil
}

// FreshPostgresImage is the image a new copy of a database starts on, such as a preview's or a
// cloned environment's: its major's current release. New storage holds no data an earlier release
// wrote, so nothing ties it to a retired one. An image Astilba never pinned is returned as given,
// for validation to refuse.
func FreshPostgresImage(image string) string {
	if r, ok := PostgresReleaseOf(image); ok {
		if current, ok := CurrentPostgres(r.Major()); ok {
			return current.Image
		}
	}
	return image
}

// PostgresMount is where an image keeps its volume. An image Astilba never pinned gets the
// current layout; validation refuses it for a managed database.
func PostgresMount(image string) string {
	if r, ok := PostgresReleaseOf(image); ok {
		return r.Mount
	}
	return "/var/lib/postgresql"
}

// PostgresMajor is the PostgreSQL major version a pinned release runs, such as "18", or "" for an
// image Astilba never pinned. A data directory one major initialised cannot be opened by another,
// so a managed volume keeps the major that first ran on it.
func PostgresMajor(image string) string {
	if r, ok := PostgresReleaseOf(image); ok {
		return strconv.Itoa(r.Major())
	}
	return ""
}

func knownPostgres(image string) bool {
	_, ok := PostgresReleaseOf(image)
	return ok
}
