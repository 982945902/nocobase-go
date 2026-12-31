// Package stockseeds registers the default NocoBase seed tasks.
package stockseeds

import (
	"os"
	"strings"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
)

const (
	authentication = "@nocobase/app-plugin-authentication"
	authorization  = "@nocobase/app-plugin-authorization"
	agents         = "@nocobase/app-plugin-agents"

	oracleTimestamp = `TO_TIMESTAMP(?, 'YYYY-MM-DD"T"HH24:MI:SS.FF3')`
	mssqlTimestamp  = `CONVERT(datetime2(3), ?, 126)`
)

// Seeds returns the stock tasks with their original TypeScript source and compiled JavaScript checksums.
func Seeds(cfg config.Config) []migration.Seed {
	admin := adminSeed{
		credentials: cfg.InitialAdmin,
		minLength:   cfg.Auth.EmailAndPassword.MinPasswordLength,
		maxLength:   cfg.Auth.EmailAndPassword.MaxPasswordLength,
		production:  os.Getenv("NODE_ENV") == "production",
	}
	return []migration.Seed{
		seed(authentication, "202608220003_authentication_create_default_admin_user",
			"4b96a41041165554cea08cd5537a9da79d3c46b273254b76f06284099326eaca",
			"5958379519ee8ac76aea392d973b4483621c6eb785e8f6c71445b1415e5669d2", admin.run),
		seed(authorization, "202608240001_authorization_create_root_set",
			"8d5c7e604afe8de0f446c0cd5bfb7297d17bd0491516724528656915e17524bb",
			"264c22bfa1f01d0c0000de4798d8fe11466bd52b048d7810d9e80343f9e4b535", rootSet(strings.ToLower(admin.username()))),
		seed(authorization, "202608250002_authorization_create_member_set",
			"f954c1e621d247c89dcf6d87bc29d43ef9f67b840149d875110760ed5b38466b",
			"c8a5d5ca1f00bb4a6792e9c33a0597a7848bc89962a3ca04bac9943bb4eec295", memberSet),
		seed(agents, "202610020007_ag_default_model_prices",
			"2ab29303972fc59406605eaf041fbfd39442ba729dbf919e8964b8d93b8f19fc",
			"953a946e2c5d06fe61b7867f7e95f3726be5881187e96b5782a9d9827a8f8039", defaultModelPrices),
		seed(authorization, "202611010001_authorization_explicit_member_assignments",
			"c6d489747c9c28d36f1f5754dac30d1fa10aa14e7c21c685d92b39899e1a5cb7",
			"5f57708d187923aa655720837701c780967bde8ed30a07eba25ac5405046179e", explicitMemberAssignments),
		seed(agents, "202611210010_ag_gpt_62_model_prices",
			"a1c60fc0e5bcc49a731711e702377a6da269d0f2d55042dd8f6d5986b8e70dda",
			"4a0ea2e410ab9bcfcd9d452ac91ffdc9f7a5f9d252e3632f07444ca60b305118", gpt62ModelPrices),
	}
}

func seed(pkg, name, checksum, legacyChecksum string, run migration.Action) migration.Seed {
	return migration.Seed{
		Source: migration.Source{PackageName: pkg, Name: name, Checksum: checksum, LegacyChecksum: legacyChecksum},
		Run:    run,
	}
}

func isMySQL(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsMySQL() bool })
	return ok && dialect.IsMySQL()
}

func isOracle(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsOracle() bool })
	return ok && dialect.IsOracle()
}

func isMSSQL(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsMSSQL() bool })
	return ok && dialect.IsMSSQL()
}

func identifier(conn migration.Conn, name string) string {
	if isMySQL(conn) {
		return "`" + name + "`"
	}
	if isMSSQL(conn) {
		return "[" + name + "]"
	}
	return `"` + name + `"`
}

func timestamp(conn migration.Conn, at time.Time, format string) string {
	if isMySQL(conn) {
		return at.UTC().Format("2006-01-02 15:04:05.000")
	}
	if isOracle(conn) || isMSSQL(conn) {
		return at.UTC().Format("2006-01-02T15:04:05.000")
	}
	return at.Format(format)
}

func now(conn migration.Conn) string {
	return timestamp(conn, time.Now(), "2006-01-02T15:04:05.000")
}
