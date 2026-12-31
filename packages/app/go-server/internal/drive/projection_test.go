package drive

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
)

func TestScriptStorageRedactsPathsAndCloudConfiguration(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "outside-link")); err != nil {
		t.Fatal(err)
	}
	cfg := storageProjectionConfig(t, root, fmt.Sprintf(`drive:
  disks:
    local:
      location: %q
      visibility: public
      url: https://fs-user:fs-password@fs.example/fs-path?fs-query=fs-signature#fs-fragment
    appRoot:
      driver: fs
      location: .
    external:
      driver: fs
      location: %q
    linked:
      driver: fs
      location: outside-link/objects
    cloud:
      driver: s3
      bucket: cloud-objects
      region: us-east-1
      endpoint: https://s3-user:s3-password@s3.example:8443/s3-path?s3-query=s3-signature#s3-fragment
      cdnUrl: https://private-cdn.example
      credentials: {accessKeyId: s3-credential-id, secretAccessKey: s3-secret-value}
    archive:
      driver: oss
      bucket: oss-objects
      region: oss-cn-hangzhou
      domain: https://oss-user:oss-password@oss.example/oss-path?oss-query=oss-signature#oss-fragment
      credentials: {accessKeyId: oss-credential-id, accessKeySecret: oss-secret-value}
    role:
      driver: oss
      region: oss-cn-hangzhou
      credentials: {provider: aliyun-ecs-ram-role, roleName: private-role-name}
`, filepath.Join(root, "..files"), filepath.Join(outside, "external-disk")))

	service := New(cfg, nil)
	projection := service.ScriptStorage()
	disks := projectionDisks(projection)
	for name, want := range map[string]string{"local": "..files/", "appRoot": "./", "external": "../outside", "linked": "../outside"} {
		if got := disks[name].(map[string]any)["location"]; got != want {
			t.Errorf("virtual location for %s = %v, want %q", name, got, want)
		}
	}
	if got := disks["local"].(map[string]any)["url"]; got != "configured" {
		t.Errorf("public URL presence = %v, want configured", got)
	}
	if got := disks["cloud"].(map[string]any)["endpoint"]; got != "https://s3.example:8443" {
		t.Errorf("projected S3 endpoint = %v", got)
	}
	archive := disks["archive"].(map[string]any)
	if archive["domain"] != "https://oss.example/configured" || archive["credentialStatus"] != "valid" {
		t.Errorf("projected OSS domain and credential status = %v, %v", archive["domain"], archive["credentialStatus"])
	}
	if got := disks["role"].(map[string]any)["credentialStatus"]; got != "valid" {
		t.Errorf("projected OSS role status = %v", got)
	}
	if got := projection["loaded"].([]string); !slices.Equal(got, []string{"appRoot", "external", "linked", "local"}) {
		t.Errorf("loaded disks = %v", got)
	}
	data, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{root, outside, "outside-link", "external-disk", "-user", "-password", "-path", "-query", "-signature", "-fragment", "-credential-id", "-secret-value", "private-role-name", "private-cdn.example", "credentials", "accessKeyId", "secretAccessKey", "accessKeySecret"} {
		if strings.Contains(string(data), value) {
			t.Errorf("projection contains private fixture value %q", value)
		}
	}
}

func TestScriptStorageSourcesAndIncompleteDisks(t *testing.T) {
	root := t.TempDir()
	cfg := storageProjectionConfig(t, root, `drive:
  disks:
    cloud:
      driver: s3
      region: us-east-1
    invalidRole:
      driver: oss
      bucket: archive-objects
      region: oss-cn-hangzhou
      credentials: {provider: unexpected-provider, roleName: private-role-name}
    missingSecret:
      driver: oss
      bucket: archive-objects
      region: oss-cn-hangzhou
      credentials: {accessKeyId: incomplete-key}
    emptyFS:
      driver: fs
`)
	service := New(cfg, nil)
	service.configure(map[string]any{
		"drive.default":                                       "cloud",
		"drive.disks.cloud.region":                            sealedCredential{},
		"drive.disks.cloud.maxFileSizeMb":                     float64(60),
		"drive.disks.cloud.credentials.secretAccessKey":      "stored-s3-secret",
		"drive.disks.unavailable.driver":                     "oss",
		"drive.disks.unavailable.bucket":                     "archive-objects",
		"drive.disks.unavailable.region":                     "oss-cn-hangzhou",
		"drive.disks.unavailable.credentials.accessKeyId":     "stored-oss-key",
		"drive.disks.unavailable.credentials.accessKeySecret": sealedCredential{},
	})

	projection := service.ScriptStorage()
	disks := projectionDisks(projection)
	provenance := projection["provenance"].(map[string]any)
	if got := projection["drive"].(map[string]any)["default"]; got != "cloud" {
		t.Errorf("default = %v, want cloud", got)
	}
	for key, want := range map[string]string{
		"drive.default":                  "store",
		"drive.disks.local.driver":       "defaults",
		"drive.disks.cloud.driver":       "deployment",
		"drive.disks.cloud.region":       "deployment",
		"drive.disks.cloud.maxFileSizeMb": "store",
	} {
		if got, _ := provenance[key].(map[string]any); got["source"] != want || len(got) != 1 {
			t.Errorf("source for %s = %v, want %q", key, got, want)
		}
	}
	cloud := disks["cloud"].(map[string]any)
	if _, present := cloud["bucket"]; present || cloud["region"] != "us-east-1" || cloud["maxFileSizeMb"] != float64(60) {
		t.Errorf("projected incomplete S3 disk = %v", cloud)
	}
	if fields := disks["emptyFS"].(map[string]any); fields["location"] != nil {
		t.Errorf("missing fs location became %v", fields["location"])
	}
	for name, want := range map[string]string{"invalidRole": "invalid", "missingSecret": "missing", "unavailable": "invalid"} {
		if got := disks[name].(map[string]any)["credentialStatus"]; got != want {
			t.Errorf("credential status for %s = %v, want %q", name, got, want)
		}
	}
	if got := projection["loaded"].([]string); !slices.Equal(got, []string{"local"}) {
		t.Errorf("loaded disks = %v", got)
	}
	cloud["region"] = "changed"
	provenance["drive.default"].(map[string]any)["source"] = "changed"
	fresh := service.ScriptStorage()
	if got := projectionDisks(fresh)["cloud"].(map[string]any)["region"]; got != "us-east-1" {
		t.Errorf("caller modified stored projection region to %v", got)
	}
	if got := fresh["provenance"].(map[string]any)["drive.default"].(map[string]any)["source"]; got != "store" {
		t.Errorf("caller modified stored projection source to %v", got)
	}
}

func TestScriptStorageWithoutDisks(t *testing.T) {
	projection := New(config.Config{}, nil).ScriptStorage()
	if len(projectionDisks(projection)) != 0 || len(projection["provenance"].(map[string]any)) != 0 {
		t.Fatalf("unexpected empty-config projection: %v", projection)
	}
	if loaded := projection["loaded"].([]string); loaded == nil || len(loaded) != 0 {
		t.Fatalf("loaded = %v, want empty array", loaded)
	}
}

func TestScriptStorageOSSDomainShapes(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  any
		want string
	}{
		{name: "root", raw: "https://files.example/", want: "https://files.example/"},
		{name: "dot segments", raw: "https://files.example/private-segment/%2e%2E?#", want: "https://files.example/configured/.."},
		{name: "empty user info", raw: "https://:@files.example", want: "https://files.example"},
		{name: "non-HTTPS", raw: "http://files.example/private-segment", want: "http://files.example/configured"},
		{name: "malformed authority", raw: "https://files.example:private-value", want: "invalid"},
		{name: "non-string", raw: map[string]any{"token": "private-value"}, want: "invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := New(config.Config{}, nil)
			service.configure(map[string]any{
				"drive.disks.archive.driver": "oss",
				"drive.disks.archive.domain": test.raw,
			})
			disk := projectionDisks(service.ScriptStorage())["archive"].(map[string]any)
			if got := disk["domain"]; got != test.want {
				t.Errorf("projected domain = %v, want %q", got, test.want)
			}
		})
	}
}

func storageProjectionConfig(t *testing.T, root, text string) config.Config {
	t.Helper()
	cfg, err := config.PreviewYAML(config.Options{Root: root, CodeDir: ".", BaseEnv: map[string]string{}}, "config.yml", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func projectionDisks(projection map[string]any) map[string]any {
	return projection["drive"].(map[string]any)["disks"].(map[string]any)
}
