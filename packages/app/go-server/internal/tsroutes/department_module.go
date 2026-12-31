package tsroutes

import (
	"fmt"
	"path/filepath"
	"strings"
)

func departmentUserModule(dir, base, text string) (string, error) {
	var start, end, prefix string
	switch {
	case pluginServer(dir, "app-plugin-department") && (base == "directory.ts" || base == "directory.js"):
		return "import { clone as structuredClone } from 'nocobase-tsroutes:department';\n" + text, nil
	case pluginServer(dir, "app-plugin-department") && (base == "reads.ts" || base == "reads.js"):
		return "import { departmentIntl as Intl } from 'nocobase-tsroutes:department';\n" + text, nil
	case pluginServer(dir, "app-plugin-users") && (base == "route-kit.ts" || base == "route-kit.js"):
		start, end = "export function requireSignIn(", "/**\n * @deprecated Use guardUsers"
		prefix = `import { every } from 'nocobase-tsroutes:department';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { authorizationToken } from '@nocobase/app-plugin-authorization';
import { USERS_ACTIONS } from '../shared/access.js';
`
	case filepath.Base(dir) == "services" && pluginServer(filepath.Dir(dir), "app-plugin-users") && (base == "users.ts" || base == "users.js"):
		start, end = "export function createUserRoleScopeRegistry(", "export interface CreateUserManagementServiceOptions"
	case pluginServer(dir, "app-plugin-users") && (base == "record-access.ts" || base == "record-access.js"):
		start, end = "export const setPrimaryDepartment", "const title ="
	default:
		return text, nil
	}
	i, j := strings.Index(text, start), strings.Index(text, end)
	if i < 0 || j <= i {
		return "", fmt.Errorf("unsupported department dependency %s", base)
	}
	return prefix + text[i:j], nil
}
