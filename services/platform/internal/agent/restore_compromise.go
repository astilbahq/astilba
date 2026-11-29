package agent

import (
	"encoding/json/v2"
	"strings"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
)

// A restored database that holds what a backup can't may come from a compromised server, and the
// owner is warned of it whatever else ends the restore: a cancel, a time limit or the agent
// stopping just after the refusal. A note that settles the restore later, because its cleanup
// couldn't be confirmed or a local operator resolved it, keeps the warning.

// The opening and closing words of each warning, which find it in a note.
const (
	runCompromiseOpen       = "Fresh restore refused: the restored database holds what a backup can't ("
	runCompromiseClose      = "Inspect the database before relying on its backups."
	recoveryCompromiseOpen  = "The restored database was refused: it holds what a backup can't ("
	recoveryCompromiseClose = "Discard it and restore an earlier snapshot."
)

// runCompromise is the note of a scheduled restore run whose database err refused.
func runCompromise(err error) string {
	return runCompromiseOpen + clusterReason(err) + "), so the database may have been compromised. Nothing uses its target volume. " + runCompromiseClose
}

// recoveryCompromise is the cause a restore onto a new server fails for when err refused its
// database.
func recoveryCompromise(err error) string {
	return recoveryCompromiseOpen + clusterReason(err) + "), so the server it was backed up from may have been compromised. Nothing uses the restored volume. " + recoveryCompromiseClose
}

// keptCompromise is the warning note gives that its restore's database may have been
// compromised, or "".
func keptCompromise(note string) string {
	for _, w := range [...]struct{ open, close string }{{runCompromiseOpen, runCompromiseClose}, {recoveryCompromiseOpen, recoveryCompromiseClose}} {
		i := strings.Index(note, w.open)
		if i < 0 {
			continue
		}
		if j := strings.Index(note[i:], w.close); j >= 0 {
			return note[i : i+j+len(w.close)]
		}
	}
	return ""
}

// keepCompromise is note, which settles a restore whose note was old, after any warning old gives
// that the restore's database may have been compromised. The warning is kept whole, and as much of
// note as fits in the length management accepts.
func keepCompromise(old, note string) string {
	kept := keptCompromise(old)
	if kept == "" {
		return note
	}
	if room := backup.NoteLimit - len(kept) - 1; len(note) > room {
		note = strings.ToValidUTF8(note[:max(0, room)], "")
	}
	return strings.TrimSpace(kept + " " + note)
}

// ownRunWarning is the warning that the database a scheduled restore refused may have been
// compromised, which the run of c, that restore's command, gives in schedules, or "".
func ownRunWarning(schedules []scheduleState, c api.ExecutionCommand) string {
	var b backup.Command
	if c.Kind != "backup" && c.Kind != "schedule" || c.Backup == nil || json.Unmarshal(*c.Backup, &b) != nil {
		return ""
	}
	for _, s := range schedules {
		if s.Installation.Policy.ID != c.ResourceId {
			continue
		}
		for _, r := range s.Runs {
			if r.ID == b.RunID {
				return keptCompromise(r.Note)
			}
		}
	}
	return ""
}
