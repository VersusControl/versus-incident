package safegotest

import (
	"fmt"
	"go/ast"
)

const servicesPackage = "github.com/VersusControl/versus-incident/pkg/services"

// intakeFunctions take an alert as it is.
var intakeFunctions = map[string]bool{"CreateIncident": true, "IngestIncident": true, "IngestIncidents": true, "IngestIncidentsFrom": true}

// DirectIntake returns the places in the Go files under root that hand an alert
// to the services package themselves. An alert from outside goes through
// pkg/controllers (CreateIncident, SNS or QueueMessage), which first removes the
// fields only Versus may set, such as the acknowledge link. Tests are left out,
// and so are the files named in skip (slash-separated, relative to root).
func DirectIntake(root string, skip ...string) ([]string, error) {
	files, err := parse(root, skip)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, file := range files {
		names := importNames(file.tree)
		var visit func(ast.Node) bool
		visit = func(node ast.Node) bool {
			report := func(name *ast.Ident) {
				found = append(found, fmt.Sprintf("%s:%d: %s of the services package takes the alert as it is; use pkg/controllers, which removes the fields only Versus may set",
					file.name, file.line(name.Pos()), name.Name))
			}
			switch use := node.(type) {
			case *ast.SelectorExpr:
				if from, ok := ast.Unparen(use.X).(*ast.Ident); ok && intakeFunctions[use.Sel.Name] && names[from.Name] == servicesPackage {
					report(use.Sel)
				}
				// The name after the dot belongs to what is before it.
				ast.Inspect(use.X, visit)
				return false
			case *ast.Ident: // the package was imported with a dot
				if intakeFunctions[use.Name] && names["."] == servicesPackage {
					report(use)
				}
			}
			return true
		}
		ast.Inspect(file.tree, visit)
	}
	return found, nil
}
