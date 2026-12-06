// astilba-lint runs the repository's own analyzers; see docs/continuous-integration.md.
package main

import (
	"github.com/astilbahq/astilba/services/platform/internal/lint/dberror"
	"github.com/astilbahq/astilba/services/platform/internal/lint/jobdetach"
	"github.com/astilbahq/astilba/services/platform/internal/lint/jsonguard"
	"github.com/astilbahq/astilba/services/platform/internal/lint/jsontag"
	"github.com/astilbahq/astilba/services/platform/internal/lint/operationview"
	"github.com/astilbahq/astilba/services/platform/internal/lint/requestbody"
	"github.com/astilbahq/astilba/services/platform/internal/lint/revisioninsert"
	"github.com/astilbahq/astilba/services/platform/internal/lint/secretkeys"
	"github.com/astilbahq/astilba/services/platform/internal/lint/testsupport"
	"github.com/astilbahq/astilba/services/platform/internal/lint/txnetwork"
	"github.com/astilbahq/astilba/services/platform/internal/lint/workspaceinsert"
	"github.com/astilbahq/astilba/services/platform/internal/lint/wsclose"
	"golang.org/x/tools/go/analysis/multichecker"
)

func main() {
	multichecker.Main(dberror.Analyzer, jobdetach.Analyzer, jsonguard.Analyzer, jsontag.Analyzer, operationview.Analyzer, requestbody.Analyzer, revisioninsert.Analyzer, secretkeys.Analyzer, testsupport.Analyzer, txnetwork.Analyzer, workspaceinsert.Analyzer, wsclose.Analyzer)
}
