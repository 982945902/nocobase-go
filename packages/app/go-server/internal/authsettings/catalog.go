package authsettings

import (
	_ "embed"
	"encoding/json"
)

//go:generate node catalog.mjs
//go:embed catalog.json
var catalogsJSON string

type catalog struct {
	Types, Fields, SignUp map[string]string
	Callback              string
	LastSignInMethod      string
}

var catalogs = func() map[string]catalog {
	var data map[string]catalog
	if err := json.Unmarshal([]byte(catalogsJSON), &data); err != nil {
		panic(err)
	}
	return data
}()

func catalogFor(locale string) catalog {
	if c, ok := catalogs[locale]; ok {
		return c
	}
	return catalogs["en-US"]
}
