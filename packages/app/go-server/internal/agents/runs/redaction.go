package runs

import (
	"slices"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/variables"
)

// Keep issued values in process memory for the life of their lease so echoed
// credentials cannot enter the event log, run summary, or failure detail.
type reportRedactions struct {
	mu   sync.Mutex
	work map[string]reportRedaction
}

type reportRedaction struct {
	expires time.Time
	replace *strings.Replacer
	values  []string
}

func (r *reportRedactions) remember(claim object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for id, item := range r.work {
		if now.After(item.expires) {
			delete(r.work, id)
		}
	}
	for _, run := range claim["runs"].([]object) {
		workspace := obj(run["workspace"])
		vars, _ := workspace["env"].([]variables.Value)
		values := make([]string, 0, len(vars)+1)
		for _, v := range vars {
			values = append(values, v.Value)
		}
		if git, ok := workspace["git"].(*host.RunGit); ok {
			for _, v := range git.Credentials {
				values = append(values, v.Password)
			}
			for _, v := range git.SSH {
				values = append(values, v.PrivateKey)
			}
		}
		cli := obj(run["cli"])
		values = append(values, text(obj(obj(cli["credential"])["content"])["token"]))
		r.add("r:"+text(obj(run["run"])["id"]), values, now)
	}
	jobs, _ := claim["jobs"].([]object)
	for _, payload := range jobs {
		job := obj(payload["job"])
		spec := obj(job["spec"])
		repo := obj(spec["repo"])
		values := []string{text(obj(repo["auth"])["token"]), text(obj(repo["ssh"])["privateKey"]), text(obj(repo["ssh"])["passphrase"])}
		env, _ := spec["env"].([]any)
		for _, value := range env {
			entry := obj(value)
			if truth(entry["secret"]) {
				values = append(values, text(entry["value"]))
			}
		}
		r.add("j:"+text(job["id"]), values, now)
	}
}

func (r *reportRedactions) rememberIssued(id, secret string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := redactionKey(id, true)
	item := r.work[key]
	if !slices.Contains(item.values, secret) {
		r.add(key, append(item.values, secret), time.Now())
	}
}

func (r *reportRedactions) add(id string, values []string, now time.Time) {
	values = slices.DeleteFunc(values, func(value string) bool { return value == "" })
	if len(values) == 0 {
		return
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(values))
	for _, value := range values {
		pairs = append(pairs, value, "[REDACTED]")
	}
	if r.work == nil {
		r.work = make(map[string]reportRedaction)
	}
	r.work[id] = reportRedaction{now.Add(7 * 24 * time.Hour), strings.NewReplacer(pairs...), values}
}

func redactionKey(id string, run bool) string {
	if run {
		return "r:" + id
	}
	return "j:" + id
}

func (r *reportRedactions) forget(id string, run bool) {
	r.mu.Lock()
	delete(r.work, redactionKey(id, run))
	r.mu.Unlock()
}

func (r *reportRedactions) apply(id string, run bool, body object) {
	r.mu.Lock()
	change := r.work[redactionKey(id, run)].replace
	r.mu.Unlock()
	if change == nil {
		return
	}
	// Credentials can appear in free-form event payloads and annotations as well
	// as in the top-level summary and failure detail.
	for _, field := range []string{"events", "summary", "detail", "repos", "result"} {
		if value, ok := body[field]; ok {
			body[field] = redactValue(change, value)
		}
	}
}

func redactValue(replace *strings.Replacer, value any) any {
	switch value := value.(type) {
	case string:
		return replace.Replace(value)
	case []any:
		for i, item := range value {
			value[i] = redactValue(replace, item)
		}
	case map[string]any:
		for key, item := range value {
			value[key] = redactValue(replace, item)
		}
	}
	return value
}
