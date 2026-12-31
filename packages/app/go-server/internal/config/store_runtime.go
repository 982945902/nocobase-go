package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
)

func layerRevision(values map[string]any) (string, error) {
	if section := record(values["config"]); section != nil {
		if _, present := section["node"]; present {
			values = maps.Clone(values)
			section = maps.Clone(section)
			delete(section, "node")
			if len(section) == 0 {
				delete(values, "config")
			} else {
				values["config"] = section
			}
		}
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(values); err != nil {
		return "", err
	}
	digest := sha256.Sum256(bytes.TrimSuffix(data.Bytes(), []byte{'\n'}))
	return hex.EncodeToString(digest[:8]), nil
}

func (c Config) StoreRuntime() map[string]any { return c.settings.storeRuntime }

func storeRuntime(values, deployed map[string]any, env map[string]string) (map[string]any, error) {
	layer := map[string]any{}
	for _, v := range templateEnvironment {
		if _, ok := env[v.name]; ok {
			set(layer, v.path, at(values, v.path))
		}
	}
	if deployed == nil {
		deployed = map[string]any{}
	}
	dep, err := layerRevision(deployed)
	if err != nil {
		return nil, err
	}
	envID, err := layerRevision(layer)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"deployment": dep, "env": envID}
	for _, key := range []string{"node.id", "sync.pollIntervalMs", "notifier.adapter"} {
		if value := at(values, "config."+key); value != nil {
			set(result, key, value)
		}
	}
	return result, nil
}
