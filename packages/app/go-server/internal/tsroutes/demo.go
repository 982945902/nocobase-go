package tsroutes

import (
	"errors"
	"nocobase.local/server/internal/demomode"
)

type demoRequest struct{}

func demoOperation(method, path string) string {
	switch method + " " + path {
	case "GET /demoMode/status":
		return "status"
	case "GET /demoMode/accounts":
		return "list"
	case "POST /demoMode/accounts/signInDefault":
		return "signInDefault"
	case "POST /demoMode/accounts/:username/signIn":
		return "signIn"
	case "GET /demoMode/configuration":
		return "read"
	case "GET /demoMode/configuration/collections":
		return "collections"
	case "PUT /demoMode/configuration/collections":
		return "configureCollections"
	case "PUT /demoMode/configuration/mocks":
		return "configureMocks"
	case "PUT /demoMode/configuration/chat":
		return "configureChat"
	case "GET /demoMode/data":
		return "statusData"
	case "POST /demoMode/data/import":
		return "import"
	case "POST /demoMode/data/clear":
		return "clear"
	case "POST /demoMode/data/resetWithPassphrase":
		return "passphrase"
	case "POST /demoMode/data/reset":
		return "reset"
	case "GET /demoMode/models/v1/models":
		return "models"
	case "POST /demoMode/models/v1/chat/completions":
		return "completion"
	}
	return ""
}
func demoModelRoute(owner string, entry declaration) bool {
	if owner != demomode.PackageName {
		return false
	}
	op := demoOperation(entry.Method, entry.Path)
	return op == "models" || op == "completion"
}
func validateDemoRoutes(spec manifest, o Options) error {
	if !o.InspectSubscriptions && (o.Demo == nil || o.AuthenticateUser == nil || o.Authorization == nil || !o.Authorization.Demo || o.Authorization.Permissions == nil) {
		return errors.New("missing demo service")
	}
	if len(spec.Routes) != 16 {
		return errors.New("incomplete demo routes")
	}
	for _, r := range spec.Routes {
		op := demoOperation(r.Method, r.Path)
		protected := op != "status" && op != "list" && op != "signIn" && op != "signInDefault" && !demoModelRoute(spec.Owner, r.declaration)
		if op == "" || r.Scope != "api" || r.Auth != protected || r.Authz != protected || r.StandaloneAuth || r.Repository != nil {
			return errors.New("invalid demo route: " + r.Path)
		}
	}
	return nil
}
