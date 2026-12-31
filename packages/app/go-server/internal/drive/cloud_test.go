package drive

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
	"nocobase.local/server/internal/stockdb"
)

func TestCloudECSMetadataTokenRenewal(t *testing.T) {
	var mu sync.Mutex
	var tokenCalls, credentialCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/latest/api/token" && r.Method == http.MethodPut {
			if r.Header.Get("X-aliyun-ecs-metadata-token-ttl-seconds") != "21600" {
				t.Error("token request has the wrong lifetime")
			}
			tokenCalls++
			fmt.Fprintf(w, "token-%d", tokenCalls)
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("X-aliyun-ecs-metadata-token") != fmt.Sprintf("token-%d", tokenCalls) || tokenCalls == 0 {
			t.Error("metadata request is missing its current token")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case ecsRolesPath:
			io.WriteString(w, "role\n")
		case ecsRolesPath + "role":
			credentialCalls++
			if tokenCalls == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"Code": "Success", "AccessKeyId": "role-id", "AccessKeySecret": "role-secret",
				"SecurityToken": "role-session", "Expiration": time.Now().Add(time.Hour).UTC(),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	provider := newECSCredentials(server.URL, "")
	for range 2 {
		value, err := provider.GetCredentials(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if value.AccessKeyID != "role-id" || value.SecurityToken != "role-session" || value.Expires == nil {
			t.Fatal("provider did not return the temporary credentials")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if tokenCalls != 2 || credentialCalls != 2 {
		t.Fatalf("unexpected metadata requests: %d token, %d credentials", tokenCalls, credentialCalls)
	}
}

func storedS3Disk(t *testing.T, endpoint string) *Disk {
	t.Helper()
	cfg, err := config.Load(config.Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cfg.SecretKeys = []config.SecretKey{{Version: 1, Key: "local-drive-protocol-test-sealing-key"}}
	keyring, err := secrets.New(cfg.SecretKeys, config.EntrySealingPurpose)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	for field, value := range map[string]string{"driver": `"s3"`, "region": `"us-east-1"`, "bucket": `"objects-test"`, "visibility": `"public"`, "endpoint": strconv.Quote(endpoint), "forcePathStyle": `true`} {
		execute(t, db, `INSERT INTO config_entries (path, value, updated_at) VALUES (?, ?, ?)`, "drive.disks.cloud."+field, value, time.Now().UTC())
	}
	for field, value := range map[string]string{"accessKeyId": "test-key", "secretAccessKey": "test-secret"} {
		path := "drive.disks.cloud.credentials." + field
		sealed, err := keyring.Seal(strconv.Quote(value), path)
		if err != nil {
			t.Fatal(err)
		}
		execute(t, db, `INSERT INTO config_entries (path, sealed_value, updated_at) VALUES (?, ?, ?)`, path, sealed, time.Now().UTC())
	}
	service := New(cfg, db)
	if err := service.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := service.Prepare(); err != nil {
		t.Fatal(err)
	}
	views, err := service.BackupDisks()
	if err != nil || len(views) == 0 || views[0] != (BackupDisk{Name: "cloud", Driver: "s3", Bucket: "objects-test"}) {
		t.Fatalf("unexpected backup locations: %v, %v", views, err)
	}
	disk, err := service.Use("cloud")
	if err != nil {
		t.Fatal(err)
	}
	return disk
}

func TestCloudObjectProtocol(t *testing.T) {
	for _, driver := range []string{"s3", "oss"} {
		t.Run(driver, func(t *testing.T) {
			region, secret, prefix, scheme, aclHeader := "us-east-1", "secretAccessKey", "/objects-test", "AWS4-HMAC-SHA256", "x-amz-acl"
			signatureQuery, credentialQuery := "X-Amz-Signature", "X-Amz-Credential"
			if driver == "oss" {
				region, secret, prefix, scheme, aclHeader = "oss-cn-hangzhou", "accessKeySecret", "", "OSS4-HMAC-SHA256", "x-oss-object-acl"
				signatureQuery, credentialQuery = "x-oss-signature", "x-oss-credential"
			}
			objects := make(map[string]string)
			acl := make(map[string]string)
			var mu sync.Mutex
			modified := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, scheme+" Credential=test-key/") &&
					!(strings.HasPrefix(query.Get(credentialQuery), "test-key/") && len(query.Get(signatureQuery)) == 64) {
					t.Errorf("%s request did not use expected signing credentials", r.Method)
					w.WriteHeader(403)
					return
				}
				key, ok := strings.CutPrefix(r.URL.Path, prefix+"/")
				if !ok {
					t.Errorf("incorrect object path %q", r.URL.Path)
					w.WriteHeader(400)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				data, exists := objects[key]
				existenceKey := key
				if driver == "oss" {
					existenceKey = strings.TrimPrefix(key, "objects-test/")
				}
				if strings.HasPrefix(existenceKey, "existence/") {
					if r.Method != http.MethodHead || query.Has("acl") {
						t.Errorf("existence check must use an object HEAD request, got %s", r.Method)
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					switch existenceKey {
					case "existence/present":
						w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
						w.Header().Set("Content-Length", "5")
						return
					case "existence/denied":
						w.WriteHeader(http.StatusForbidden)
						return
					default:
						w.WriteHeader(http.StatusNotFound)
						return
					}
				}
				if query.Has("acl") {
					if !exists {
						w.WriteHeader(404)
						return
					}
					if r.Method == http.MethodPut {
						acl[key] = r.Header.Get(aclHeader)
						return
					}
					w.Header().Set("Content-Type", "application/xml")
					if driver == "oss" {
						fmt.Fprintf(w, "<AccessControlPolicy><AccessControlList><Grant>%s</Grant></AccessControlList></AccessControlPolicy>", acl[key])
					} else if acl[key] == "public-read" {
						io.WriteString(w, `<AccessControlPolicy xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><AccessControlList><Grant><Grantee xsi:type="Group"><URI>http://acs.amazonaws.com/groups/global/AllUsers</URI></Grantee><Permission>READ</Permission></Grant></AccessControlList></AccessControlPolicy>`)
					} else {
						io.WriteString(w, "<AccessControlPolicy><AccessControlList/></AccessControlPolicy>")
					}
					return
				}
				switch r.Method {
				case http.MethodGet, http.MethodHead:
					if !exists {
						w.WriteHeader(404)
						return
					}
					w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
					w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					if disposition := query.Get("response-content-disposition"); disposition != "" {
						w.Header().Set("Content-Disposition", disposition)
					}
					if r.Method == http.MethodGet {
						io.WriteString(w, data)
					}
				case http.MethodPut:
					if r.Header.Get("If-None-Match") == "*" || r.Header.Get("x-oss-forbid-overwrite") == "true" {
						if exists {
							w.WriteHeader(412)
							return
						}
					}
					body, err := io.ReadAll(r.Body)
					if err != nil || int64(len(body)) != r.ContentLength {
						t.Errorf("unframed object upload: %v", err)
						w.WriteHeader(400)
						return
					}
					objects[key], acl[key] = string(body), r.Header.Get(aclHeader)
					if string(body) == "hello" && acl[key] != "private" {
						t.Errorf("initial PUT used ACL %q, want private", acl[key])
					}
					w.Header().Set("ETag", `"local-object"`)
				case http.MethodDelete:
					delete(objects, key)
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected request method %s", r.Method)
					w.WriteHeader(405)
				}
			}))
			defer server.Close()

			entry := map[string]any{"driver": driver, "region": region, "bucket": "objects-test", "visibility": "public",
				"credentials": map[string]any{"accessKeyId": "test-key", secret: "test-secret"}}
			var disk *Disk
			if driver == "s3" {
				plain := httptest.NewServer(server.Config.Handler)
				defer plain.Close()
				disk = storedS3Disk(t, plain.URL)
			} else {
				entry["domain"] = server.URL
				configured := describeDisk(config.Paths{}, "cloud", "cloud", entry, func(...string) string { return "config" }, false)
				disk = configured.disk
				if disk == nil {
					t.Fatal(configured.description.Problems)
				}
				disk.cloud = newOSSBackend(entry, "objects-test", region, "public", server.Client().Transport)
			}

			for _, check := range []struct {
				key               string
				exists, forbidden bool
			}{
				{"existence/present", true, false},
				{"existence/missing", false, false},
				{"existence/denied", false, true},
			} {
				exists, err := disk.Exists(t.Context(), check.key)
				if exists != check.exists || (err != nil) != check.forbidden {
					t.Errorf("exists(%q) = %t, %v", check.key, exists, err)
				}
			}
			key := "nested/é +#%.bin"
			if _, err := disk.put(t.Context(), key, strings.NewReader("oversize"), -1, 3, true, false); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("oversize upload: %v", err)
			}
			stream := func(value string) io.Reader { return struct{ io.Reader }{strings.NewReader(value)} }
			if _, err := disk.put(t.Context(), key, stream("short"), 6, 6, true, false); !errors.Is(err, ErrSizeMismatch) {
				t.Fatalf("upload with an incorrect size: %v", err)
			}
			if _, err := disk.put(t.Context(), key, stream("hello"), 5, 5, true, true); err != nil {
				t.Fatal(err)
			}
			if _, err := disk.put(t.Context(), key, strings.NewReader("no"), 2, 5, true, false); !errors.Is(err, fs.ErrExist) {
				t.Fatalf("conditional duplicate write: %v", err)
			}
			if metadata, err := disk.Metadata(key); err != nil || metadata.Size != 5 || metadata.Visibility != "private" || !metadata.ModifiedAt.Equal(modified) {
				t.Fatalf("metadata = %+v, %v", metadata, err)
			}
			file, err := disk.Open(key)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(file)
			file.Close()
			if err != nil || string(body) != "hello" {
				t.Fatalf("download = %q, %v", body, err)
			}
			service := &Service{disks: map[string]diskEntry{disk.Name(): {disk: disk}}}
			record, err := service.Upload(t.Context(), UploadOptions{Disk: disk.Name(), Private: true}, UploadInput{Filename: "report.html", Body: strings.NewReader("<p>data</p>")})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodGet, "https://app.example.test/files/"+record.ID+".html", nil)
			options := DownloadOptions{Public: true, Redirect: true, AccessPaths: []string{"/files/"}}
			redirect := httptest.NewRecorder()
			if err := service.ServeDownload(redirect, request, record, options); err != nil || redirect.Code != 302 || redirect.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatal(redirect.Code, err)
			}
			location, err := url.Parse(redirect.Header().Get("Location"))
			if err != nil || location.Query().Get(signatureQuery) == "" || location.Query().Get("response-content-disposition") != AttachmentDisposition(record.Filename) {
				t.Fatal("missing signed attachment disposition")
			}
			request.Host = location.Host
			options.AccessPaths = []string{"/"}
			if err := service.ServeDownload(httptest.NewRecorder(), request, record, options); err == nil {
				t.Fatal("allowed redirect to same file route")
			}
			if err := disk.Delete(record.Key); err != nil {
				t.Fatal(err)
			}
			options.AccessPaths = nil
			if err := service.ServeDownload(httptest.NewRecorder(), request, record, options); err == nil {
				t.Fatal("redirected to missing object")
			}
			disposition := `attachment; filename="test.bin"`
			signed, err := disk.SignedURL(t.Context(), key, disposition, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			response, err := server.Client().Get(signed)
			if err != nil {
				t.Fatal("unable to redeem signed loopback URL")
			}
			response.Body.Close()
			if response.StatusCode != 200 || response.Header.Get("Content-Disposition") != disposition {
				t.Fatalf("signed response status = %d", response.StatusCode)
			}
			if err := disk.SetVisibility(key, "public"); err != nil {
				t.Fatal(err)
			}
			address, err := disk.URL(key)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := url.Parse(address)
			if err != nil || parsed.Path != prefix+"/"+key || parsed.RawQuery != "" {
				t.Fatalf("bad public URL")
			}
			for range 2 {
				if err := disk.Delete(key); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := disk.Open(key); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("after delete: %v", err)
			}
		})
	}
}
