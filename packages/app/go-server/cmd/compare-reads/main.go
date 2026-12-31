// Command compare-reads compares two independent local installations created from
// the same fixture. It never logs request credentials or response contents.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
)

const appBasePath = "/main"

type deployment struct {
	origin string
	client *http.Client
	login  readSample
}

func connect(port int, login []byte, observe bool) deployment {
	if port < 1 || port > 65535 {
		log.Fatal("expected local TCP port")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		log.Fatal(err)
	}
	d := deployment{
		origin: fmt.Sprintf("http://127.0.0.1:%d", port),
		client: &http.Client{Jar: jar, Timeout: 15 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	attempt := d.read("/api/auth/sign-in/username", login, observe)
	if attempt.status != http.StatusOK {
		log.Fatalf("login on port %d returned %d", port, attempt.status)
	}
	if observe {
		d.login = attempt
	}
	return d
}
func (d deployment) fetch(path string, login []byte) (int, any) {
	status, body, err := d.request(path, login)
	if err != nil {
		log.Fatalf("%s: %v", path, err)
	}
	return status, body
}

func (d deployment) request(path string, login []byte) (int, any, error) {
	method := "GET"
	if login != nil {
		method = "POST"
	}
	req, err := http.NewRequest(method, d.origin+appBasePath+path, bytes.NewReader(login))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Origin", d.origin)
	req.Header.Set("X-Request-Id", "compare-fixed")
	req.Header.Set("Accept-Language", "en-US")
	if login != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	const limit = 32 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return 0, nil, errors.New("cannot read response")
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "json") {
		var result any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if dec.Decode(&result) != nil || dec.Decode(&struct{}{}) != io.EOF {
			return 0, nil, errors.New("invalid JSON response")
		}
		return resp.StatusCode, result, nil
	}
	return resp.StatusCode, data, nil
}
func differences(a, b any) []string {
	fields := make(map[string]struct{})
	var compare func(string, any, any)
	compare = func(path string, a, b any) {
		if len(fields) >= 32 {
			return
		}
		switch x := a.(type) {
		case map[string]any:
			if y, ok := b.(map[string]any); ok {
				names := make([]string, 0, len(x)+len(y))
				for key := range x {
					names = append(names, key)
				}
				for key := range y {
					if _, exists := x[key]; !exists {
						names = append(names, key)
					}
				}
				slices.Sort(names)
				for _, key := range names {
					left, l := x[key]
					right, r := y[key]
					if len(key) > 64 || strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
						key = "*"
					}
					if !l {
						fields[path+"."+key+"(+)"] = struct{}{}
					} else if !r {
						fields[path+"."+key+"(-)"] = struct{}{}
					} else {
						compare(path+"."+key, left, right)
					}
					if len(fields) >= 32 {
						break
					}
				}
				return
			}
		case []any:
			if y, ok := b.([]any); ok {
				if len(x) != len(y) {
					fields[fmt.Sprintf("%s[%d/%d]", path, len(x), len(y))] = struct{}{}
				}
				for i := range min(len(x), len(y)) {
					compare(path+"[]", x[i], y[i])
				}
				return
			}
		}
		if !reflect.DeepEqual(a, b) {
			fields[path] = struct{}{}
		}
	}
	compare("$", a, b)
	result := make([]string, 0, len(fields))
	for field := range fields {
		result = append(result, field)
	}
	slices.Sort(result)
	return result
}
func main() {
	reference := flag.Int("reference", 0, "reference port")
	candidate := flag.Int("candidate", 0, "Go port")
	document := flag.String("openapi", "", "original OpenAPI export")
	username := flag.String("username", "", "isolated admin username")
	password := flag.String("password-file", "", "isolated admin password file")
	fields := flag.Bool("fields", false, "show mismatched JSON field paths and list sizes without values")
	semantic := flag.Bool("semantic", false, "report validated deployment-specific differences separately from strict parity")
	referenceDatabase := flag.String("reference-database", "", "expected default PostgreSQL database name on the reference deployment (required with -semantic)")
	candidateDatabase := flag.String("candidate-database", "", "expected default PostgreSQL database name on the Go deployment (required with -semantic)")
	sessionTTL := flag.Duration("session-ttl", 7*24*time.Hour, "expected remembered session lifetime for both deployments (with -semantic)")
	jobsRuleRevisionFile := flag.String("candidate-jobs-rule-revision-file", "", "local file containing the native heartbeat rule revision (optional with -semantic)")
	probeRealtimeRooms := flag.Bool("probe-realtime-rooms", false, "validate realtime room ownership with extra GETs (with -semantic and request logging disabled on both fixtures)")
	flag.Parse()
	if *reference == *candidate || *username == "" || *password == "" || *document == "" ||
		*semantic && (*referenceDatabase == "" || *candidateDatabase == "" || *sessionTTL <= 0) {
		flag.Usage()
		os.Exit(2)
	}
	data, err := os.ReadFile(*document)
	if err != nil {
		log.Fatal(err)
	}
	var schema struct {
		Paths map[string]map[string]struct{ Parameters []struct{ Required bool } }
	}
	if err = json.Unmarshal(data, &schema); err != nil {
		log.Fatal(err)
	}
	var paths []string
	for path, methods := range schema.Paths {
		op, ok := methods["get"]
		if !ok || !strings.HasPrefix(path, "/api/") || strings.ContainsAny(path, "{}?#") {
			continue
		}
		required := false
		for _, p := range op.Parameters {
			if p.Required {
				required = true
				break
			}
		}
		if !required {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		log.Fatal("no reads found")
	}
	paths = append(paths, "/api/apiKeys/objects/none", "/api/apiKeys/scopeObjects/none", "/api/apiKeys/none/catalog", "/api/authorization/permissionSets/subjects/user", "/api/authorization/permissionSets/root/assignments")
	slices.Sort(paths)
	secret, err := os.ReadFile(*password)
	if err != nil {
		log.Fatal(err)
	}
	login, err := json.Marshal(map[string]string{"username": *username, "password": strings.TrimRight(string(secret), "\r\n")})
	if err != nil {
		log.Fatal(err)
	}
	a, b := connect(*reference, login, *semantic), connect(*candidate, login, *semantic)
	var observations map[string]readPair
	if *semantic {
		observations = make(map[string]readPair, len(semanticPaths))
	}
	codes, exact := 0, 0
	for _, path := range paths {
		observe := *semantic && slices.Contains(semanticPaths[:], path)
		referenceRead, candidateRead := a.read(path, nil, observe), b.read(path, nil, observe)
		if observe {
			observations[path] = readPair{referenceRead, candidateRead}
		}
		left, x := referenceRead.status, referenceRead.body
		right, y := candidateRead.status, candidateRead.body
		if left == right {
			codes++
			if reflect.DeepEqual(x, y) {
				exact++
				continue
			}
		}
		fmt.Printf("%d %d %s\n", left, right, path)
		if *fields {
			fmt.Println("  ", strings.Join(differences(x, y), " "))
		}
	}
	fmt.Printf("requests=%d same_status=%d same_status_and_body=%d\n", len(paths), codes, exact)
	if *semantic {
		referenceFacts := semanticFacts{appURL: a.origin + appBasePath, database: *referenceDatabase, login: a.login}
		candidateFacts := semanticFacts{appURL: b.origin + appBasePath, database: *candidateDatabase, login: b.login}
		candidateFacts.jobsRuleRevision = readJobsRuleRevision(*jobsRuleRevisionFile)
		if state := observations[realtimeStatePath]; *probeRealtimeRooms && state.ok() {
			referenceFacts.realtimeRoom = a.observeRealtimeRoom(state.reference, *username)
			candidateFacts.realtimeRoom = b.observeRealtimeRoom(state.candidate, *username)
		}
		reportSemantic(os.Stdout, observations, referenceFacts, candidateFacts, *username, *sessionTTL, len(paths)-exact)
	}
	if exact != len(paths) {
		os.Exit(1)
	}
}
