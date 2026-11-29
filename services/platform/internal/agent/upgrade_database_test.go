package agent

import "testing"

// pg_hba_file_rules can't tell a quoted token from a keyword, so a file with one outside its
// comments differs from the image's, whose comments quote words (PLAT-648).
func TestPlainAuthenticationFileLooksOutsideComments(t *testing.T) {
	for text, plain := range map[string]bool{
		"# \"local\" is for Unix domain socket connections only\nlocal all all trust\n": true,
		"host all all all scram-sha-256 # \"all\" or @file\n":                           true,
		"host \"all\" all all scram-sha-256\n":                                          false,
		"host all @admins all scram-sha-256\n":                                          false,
		"host all \"#\" all scram-sha-256\n":                                            false,
	} {
		if plainAuthenticationFile(text) != plain {
			t.Errorf("%q: want plain %t", text, plain)
		}
	}
}
