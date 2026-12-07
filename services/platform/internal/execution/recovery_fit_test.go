package execution

import (
	"fmt"
	"testing"

	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/portability"
)

// A root's next window holds every change until a base overflows, then as many as the measures
// so far say fit the envelope, always fewer than the last base held.
func TestRecoveryFitLimit(t *testing.T) {
	limit := deployment.RecoveryEnvelopeLimit
	for name, c := range map[string]struct {
		fit  recoveryFit
		want int
	}{
		"nothing measured": {nil, portability.AllChanges},
		// Twice the envelope for 9,000 changes: 95% of the envelope holds 4,275.
		"one overflow scales down": {recoveryFit{{9000, 2 * limit}}, 4275},
		// Twice the envelope for 10,000 changes and 1.2 times it for 5,000: 0.16 of the envelope
		// per thousand changes over a fixed 0.4 of it, which a shorter window doesn't shrink, so
		// 3,437 fit in 95% of it, where scaling the last measure down would give 3,958.
		"later overflows fit a line": {recoveryFit{{10000, 2 * limit}, {5000, limit * 6 / 5}}, 3437},
		// A measure that grew with fewer changes says nothing about the line; scaling still shrinks.
		"a line that doesn't fall": {recoveryFit{{4000, limit + 10}, {3000, 2 * limit}}, 1425},
		// A fixed part beyond the envelope's budget leaves room for no changes at all.
		"never fewer than none": {recoveryFit{{2000, 2 * limit}, {1000, limit / 10 * 19}}, 0},
	} {
		if got := c.fit.limit(); got != c.want {
			t.Errorf("%s: limit %d, want %d", name, got, c.want)
		}
	}
}

// A stored fit is read as untrusted: one a checkpoint pass couldn't have recorded is refused, and
// the pass then captures the whole window.
func TestRecoveryFitDecoding(t *testing.T) {
	limit := deployment.RecoveryEnvelopeLimit
	if fit, err := decodeRecoveryFit(fmt.Appendf(nil, `[{"changes":9000,"bytes":%d},{"changes":4000,"bytes":%d}]`, 2*limit, limit+1)); err != nil || len(fit) != 2 || fit[1] != (recoverySize{4000, limit + 1}) {
		t.Fatalf("a recorded fit decoded as %v, %v", fit, err)
	}
	for name, raw := range map[string]string{
		"not JSON":              `{`,
		"not a list":            `{"changes":9000,"bytes":2000000}`,
		"null":                  `null`,
		"empty":                 `[]`,
		"as many as are sealed": fmt.Sprintf(`[{"changes":9,"bytes":%d},{"changes":8,"bytes":%[1]d},{"changes":7,"bytes":%[1]d}]`, 2*limit),
		"no changes":            fmt.Sprintf(`[{"changes":0,"bytes":%d}]`, 2*limit),
		"negative changes":      fmt.Sprintf(`[{"changes":-5,"bytes":%d}]`, 2*limit),
		"absurd changes":        fmt.Sprintf(`[{"changes":%d,"bytes":%d}]`, portability.MaxArchiveBytes+1, 2*limit),
		"a base that fit":       fmt.Sprintf(`[{"changes":9000,"bytes":%d}]`, limit),
		"no size":               `[{"changes":9000}]`,
		"absurd size":           fmt.Sprintf(`[{"changes":9000,"bytes":%d}]`, recoveryFitBytes+1),
		"overflowing size":      `[{"changes":9000,"bytes":1e30}]`,
		"unknown member":        fmt.Sprintf(`[{"changes":9000,"bytes":%d,"limit":1}]`, 2*limit),
	} {
		if fit, err := decodeRecoveryFit([]byte(raw)); err == nil {
			t.Errorf("%s: decoded as %v", name, fit)
		}
	}
}
