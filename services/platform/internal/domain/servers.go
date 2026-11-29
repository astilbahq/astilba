package domain

import "fmt"

// MaxServers is the most servers a workspace has, revoked ones included, since a server is never
// deleted. Adding one past it is refused, by CreateServer and by importing an archive, so the reads
// that list a workspace's servers read this many and leave none out: the servers list, and the
// alert sweep that notices a server going silent or revoked. Offline recovery refuses to leave
// more. A hosted entitlement's server limit is at most this. Two copies can't use the constant and
// must change with it: the listServers response's maxItems in contracts/platform/openapi.yaml, and
// hosted_subscriptions' server_limit check in db/migrations/00008_hosted_beta.sql.
const MaxServers = 100

// ServerLimitReached refuses a new server in a workspace that already has MaxServers.
var ServerLimitReached = &Error{Code: "conflict", Message: fmt.Sprintf("This workspace has %d servers, the most a workspace can have. Revoked servers count towards it.", MaxServers)}

// TooManyServers refuses an archive that holds more servers than a workspace can have.
func TooManyServers(n int) error {
	return &Error{Code: "invalid_input", Message: fmt.Sprintf("The archive holds %d servers, more than the %d a workspace can have, revoked ones included. An export never writes more, so this archive was changed after it was exported.", n, MaxServers), Fields: []string{"archive.servers"}}
}
