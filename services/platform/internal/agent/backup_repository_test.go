package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
)

// A backup writes only a manifest a restore can read. A database's server gives some of what it
// holds, and a hostile superuser can give it any text; a manifest that would be longer than a
// restore reads, as escaped text can be, is refused, and nothing is written.
func TestWriteManifestRefusesOneNoRestoreCanRead(t *testing.T) {
	dir := t.TempDir()
	m := backup.Manifest{Recipe: backup.Recipe, Roles: []backup.Role{}, Extensions: []string{}, ServerSettings: map[string]string{"lc_time": "C"}}
	raw, err := writeManifest(dir, m)
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err != nil || !bytes.Equal(stored, raw) {
		t.Fatalf("the manifest written isn't the one returned: %v", err)
	}
	// Each < is written escaped, six bytes long.
	m.ServerSettings["lc_time"] = strings.Repeat("<", backup.MaxManifestBytes/6+1)
	dir = t.TempDir()
	if _, err = writeManifest(dir, m); err == nil || err.Error() != "the backup's manifest is longer than a restore reads" {
		t.Fatalf("a manifest no restore reads wasn't refused: %v", err)
	}
	if _, err = os.Stat(filepath.Join(dir, "manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused manifest was written: %v", err)
	}
}
