package jobdetach_test

import (
	"testing"

	"github.com/astilbahq/astilba/services/platform/internal/lint/jobdetach"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), jobdetach.Analyzer, "example/internal/execution", "example/internal/auth")
}
