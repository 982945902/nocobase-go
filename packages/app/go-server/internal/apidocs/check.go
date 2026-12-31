package apidocs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Problem describes a defect in the deployed API document and how to fix it.
type Problem struct {
	Message string `json:"message"`
	Fix     string `json:"fix"`
}

const (
	undeclaredFix = "Add describeRoute({ tags, summary, operationId, responses }) to the route, after its authentication and " +
		"permission middleware and before its apiValidator(...) calls, with tags the plugin name in PascalCase and an " +
		"operationId of namespace + verb + resource. Only a route the specification lets you hide (the application " +
		"shell, a browser-only flow, the docs routes, a transport endpoint, an unconfigured fallback) takes " +
		"describeRoute({ hide: true }) instead, with a comment saying why."
	forwardedFix = "A runtime dispatcher forwards this path to something the document cannot describe. Register a Hono router " +
		"whose routes declare describeRoute(...) instead: through authz.routes.add(path, createRouteHandler(router)) " +
		"for the authorization plugin, or apiDocs.addApiRouter({ owner, prefix, scope, router }) for a plugin's own " +
		"dispatcher. A route declared outside the forwarded path is never reached: move it under that path or delete it."
	missingFix = "Complete its describeRoute(...): tags is the plugin name in PascalCase, summary an English verb phrase, and " +
		"operationId namespace + verb + resource in camelCase, such as ordersListOrders."
	duplicateFix = "Rename one of the two operationIds. They are unique across the application, so start each with the namespace " +
		"of the plugin that owns the route."
	runActionFix = "Declare the route’s business action in describeRoute(...), for example ...cliRoute({ action: 'orders/read' }). " +
		"Use the registered resource ID and action name; a route that any one of several actions opens lists them in " +
		"requiresAny instead. Include the action in the configuration of each agent whose runs should be allowed to call the route. " +
		"Check that permission in the route’s guard or handler. " +
		"If the route only acts on the calling run itself, such as its own context, conversation, or attachments, " +
		"use the agents plugin's RUN_SELF_ACTION ('agents.runs/self'), which every run holds. " +
		"Never use it for a route that reads or changes business data."
	agentReadFix = "For an application-owned read route, declare runToken in its own security, accept scoped credentials, and " +
		"map its CLI action to the route's permission. To keep it closed to agents, set 'x-agent-read-opt-out' " +
		"to a reason in the GET's own describeRoute(...), including when it is hidden."
	schemaFix = "A $ref points nowhere or a component has a generated name. Give a schema that several routes share a unique " +
		".meta({ ref: '<PluginName><Thing>' }) and do not reuse a ref for two different schemas; run " +
		"nocobase openapi check to see the same list."
)

var (
	checkHTTPMethods = [...]string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}
	checkCLIMethods  = [...]string{"get", "post", "put", "patch", "delete"}
	generatedName    = regexp.MustCompile(`^__schema[0-9]+$`)
	componentName    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	commandWord      = regexp.MustCompile(`[A-Za-z0-9]`)
	encodePointer    = strings.NewReplacer("~", "~0", "/", "~1")
	decodePointer    = strings.NewReplacer("~1", "/", "~0", "~")
)

type checkCommand struct {
	ID          string `json:"id"`
	OperationID string `json:"operationId"`
}

// RouteInventory holds route declarations captured from the application at packaging time.
// AgentReads records the application-owned GETs separately because their policy
// must be on the endpoint's own declaration, including for hidden routes.
type RouteInventory struct {
	Routes     []CheckRoute     `json:"routes"`
	AgentReads []CheckAgentRead `json:"agentReads"`
}

// CheckRoute describes an effective route. Path is the router path used in
// diagnostics and OpenAPIPath is its counterpart in the exported document.
type CheckRoute struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	OpenAPIPath string `json:"openApiPath"`
	Declared    bool   `json:"declared"`
	Hidden      bool   `json:"hidden"`
	OperationID string `json:"operationId"`
	Reason      string `json:"reason"`
}

// CheckAgentRead describes the endpoint-local access metadata of an owned GET.
type CheckAgentRead struct {
	Path     string `json:"path"`
	Declared bool   `json:"declared"`
	RunToken bool   `json:"runToken"`
	OptOut   string `json:"optOut"`
}

// Check checks a served OpenAPI document and its deployed CLI catalog. The
// optional ownership map is keyed by "METHOD /openapi/{path}". A true entry
// marks an application route, a false entry marks an override, and missing
// entries are outside application scope. With no map, the default scope is all
// documented operations and their referenced components. With all set, Check
// also scans the rest of the document, including unused components.
func Check(body, cli []byte, all bool, owned ...map[string]bool) ([]Problem, error) {
	var ownership map[string]bool
	if len(owned) != 0 {
		ownership = owned[0]
	}
	return CheckWithInventory(body, cli, all, ownership, nil)
}

// CheckWithInventory also checks runtime declarations and uses their operation
// IDs and agent-read policies. A nil inventory uses the exported document alone.
func CheckWithInventory(body, cli []byte, all bool, ownership map[string]bool, inventory *RouteInventory) ([]Problem, error) {
	doc, err := decodeCheckDocument(body)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Commands []checkCommand `json:"commands"`
	}
	if err := json.Unmarshal(cli, &manifest); err != nil {
		return nil, fmt.Errorf("decode agents CLI catalog: %w", err)
	}
	if manifest.Commands == nil {
		return nil, fmt.Errorf("agents CLI catalog is missing its commands array")
	}

	paths := doc.get("paths").object()

	problems := make([]Problem, 0)
	var declarations map[string]string
	if inventory != nil {
		declarations = checkRoutes(inventory, ownership, all, &problems)
	}
	var operations []checkedOperation
	seen := make(map[string]checkedOperation)
	selected := make(map[string]bool)
	for _, path := range paths.keys() {
		item := paths.get(path).object()
		for _, method := range checkHTTPMethods {
			value := item.get(method)
			if value.object() == nil && value.array() == nil {
				continue
			}
			op := value.object()
			name := strings.ToUpper(method) + " " + path
			applicationRoute, scoped := ownership[name]
			if inventory == nil && applicationRoute && method == "get" && !hasRunToken(op) && !hasText(op.get("x-agent-read-opt-out").text()) {
				problems = append(problems, Problem{name + ": must declare runToken or an explicit agent read opt-out.", agentReadFix})
			}
			if all || ownership == nil || scoped {
				selected[name] = true
			}
			operations = append(operations, checkedOperation{path: path, method: method, name: name, value: value})
		}
	}
	for _, op := range operations {
		metadata := op.value.object()
		operationID := metadata.get("operationId").text()
		if selected[op.name] {
			hasID := hasText(operationID)
			if declaredID, ok := declarations[op.name]; ok {
				hasID = hasText(declaredID) && metadata.get("operationId").truthy()
			}
			checkOperation(op.name, metadata, hasID, &problems)
		}
		if operationID == "" {
			continue
		}
		if first, exists := seen[operationID]; !exists {
			seen[operationID] = op
		} else if selected[op.name] || selected[first.name] {
			problems = append(problems, Problem{fmt.Sprintf("%s: operationId %s is already used by %s.", op.name, operationID, first.name), duplicateFix})
		}
	}
	checkCLIGroups(paths, manifest.Commands, selected, &problems)
	checkSchemas(doc, paths, operations, selected, all, &problems)
	return problems, nil
}

type checkedOperation struct {
	path, method, name string
	value              checkValue
}

func checkRoutes(inventory *RouteInventory, ownership map[string]bool, all bool, problems *[]Problem) map[string]string {
	declarations := make(map[string]string)
	for _, route := range inventory.Routes {
		key := route.Method + " " + route.OpenAPIPath
		if route.Declared {
			if !route.Hidden {
				declarations[key] = route.OperationID
			}
			continue
		}
		if _, scoped := ownership[key]; !all && ownership != nil && !scoped {
			continue
		}
		name := route.Method + " " + route.Path
		if route.Reason != "" {
			*problems = append(*problems, Problem{name + ": " + route.Reason, forwardedFix})
		} else {
			*problems = append(*problems, Problem{name + ": declares neither describeRoute({...}) nor describeRoute({ hide: true }).", undeclaredFix})
		}
	}
	for _, read := range inventory.AgentReads {
		if read.Declared && !read.RunToken && !hasText(read.OptOut) {
			*problems = append(*problems, Problem{"GET " + read.Path + ": must declare runToken or an explicit agent read opt-out.", agentReadFix})
		}
	}
	return declarations
}

func hasRunToken(op *checkObject) bool {
	for _, requirement := range op.get("security").array() {
		if requirement.object().has("runToken") {
			return true
		}
	}
	return false
}

func hasText(value string) bool {
	return strings.TrimFunc(value, func(r rune) bool {
		return unicode.Is(unicode.Zs, r) || strings.ContainsRune("\t\n\v\f\r\u2028\u2029\ufeff", r)
	}) != ""
}

func checkOperation(name string, op *checkObject, hasID bool, problems *[]Problem) {
	cli := op.get("x-cli").object()
	identities := cli.get("identities").array()
	personOnly := len(identities) == 1 && identities[0].text() == "person"
	id := op.get("operationId")
	if hasRunToken(op) && !personOnly && id.text() != "cliGetManifest" && id.text() != "cliGetReference" &&
		!cli.get("action").truthy() && len(cli.get("requiresAny").array()) == 0 {
		*problems = append(*problems, Problem{name + ": accepts a run token but declares no business action.", runActionFix})
	}
	var missing []string
	if len(op.get("tags").array()) == 0 {
		missing = append(missing, "tags")
	}
	if !hasText(op.get("summary").text()) {
		missing = append(missing, "summary")
	}
	if !hasID {
		missing = append(missing, "operationId")
	}
	if len(missing) != 0 {
		*problems = append(*problems, Problem{name + ": is documented without " + strings.Join(missing, ", ") + ".", missingFix})
	}
}

func isRepositoryEndpoint(method, path string) bool {
	if method != "post" {
		return false
	}
	segments := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	if len(segments) != 3 || segments[0] != "api" || strings.HasPrefix(segments[1], "{") {
		return false
	}
	switch segments[2] {
	case "findMany", "findOne", "count", "aggregate", "groupBy", "exists", "createOne", "updateOne", "deleteOne":
		return true
	}
	return false
}

func checkCLIGroups(paths *checkObject, commands []checkCommand, selected map[string]bool, problems *[]Problem) {
	type cliOperation struct {
		name, tag         string
		named, repository bool
	}
	operations := make(map[string]cliOperation)
	for _, path := range paths.keys() {
		item := paths.get(path).object()
		for _, method := range checkCLIMethods {
			op := item.get(method).object()
			id, tags := op.get("operationId").text(), op.get("tags").array()
			if id == "" || len(tags) == 0 || tags[0].text() == "" {
				continue
			}
			operations[id] = cliOperation{
				name:       strings.ToUpper(method) + " " + path,
				tag:        tags[0].text(),
				named:      commandWord.MatchString(op.get("x-cli").object().get("command").text()),
				repository: isRepositoryEndpoint(method, path),
			}
		}
	}
	type derivedCommand struct {
		name  string
		words []string
	}
	type tagCommands struct {
		groups  map[string]bool
		derived []derivedCommand
	}
	tags := make(map[string]*tagCommands)
	var tagOrder []string
	ids := make(map[string]bool)
	for _, cmd := range commands {
		ids[cmd.ID] = true
		op, exists := operations[cmd.OperationID]
		if !exists || op.repository {
			continue
		}
		entry := tags[op.tag]
		if entry == nil {
			entry = &tagCommands{groups: make(map[string]bool)}
			tags[op.tag] = entry
			tagOrder = append(tagOrder, op.tag)
		}
		words := strings.Split(cmd.ID, ":")
		if op.named {
			entry.groups[words[0]] = true
		} else {
			entry.derived = append(entry.derived, derivedCommand{op.name, words})
		}
	}
	for _, tag := range tagOrder {
		entry := tags[tag]
		if len(entry.groups) == 0 || len(entry.derived) == 0 {
			continue
		}
		groups := make([]string, 0, len(entry.groups))
		for group := range entry.groups {
			groups = append(groups, group)
		}
		sort.Strings(groups)
		listed := "`" + strings.Join(groups, "`, `") + "`"
		for _, cmd := range entry.derived {
			if entry.groups[cmd.words[0]] || !selected[cmd.name] {
				continue
			}
			group, tail := suggestedCLIGroup(groups, cmd.words)
			suggestion, suggestionID := group, group
			if len(tail) != 0 {
				suggestion += " " + strings.Join(tail, " ")
				suggestionID += ":" + strings.Join(tail, ":")
			}
			fix := fmt.Sprintf("Add ...cliRoute({ command: '%s' }) to this route's describeRoute(...), adjusting the words if another name under %s fits better, so it is listed beside the other %s commands.", suggestion, listed, tag)
			if ids[suggestionID] {
				fix += fmt.Sprintf(" `%s` is already another route's command, so choose a free name under %s.", suggestion, listed)
			}
			fix += " If the route should not be a CLI or MCP command, add ...cliRoute(false) instead."
			message := fmt.Sprintf("%s: the other %s routes name their CLI commands under %s, but this one names none, so the CLI and MCP derive `%s` from the tag and list it as a separate `%s` group.", cmd.name, tag, listed, strings.Join(cmd.words, " "), cmd.words[0])
			*problems = append(*problems, Problem{message, fix})
		}
	}
}

func suggestedCLIGroup(groups, words []string) (string, []string) {
	for at, word := range words {
		for _, group := range groups {
			if word == group || word == group+"s" || word+"s" == group {
				return group, words[at+1:]
			}
		}
	}
	return groups[0], words[1:]
}

func checkSchemas(doc, paths *checkObject, operations []checkedOperation, selected map[string]bool, all bool, problems *[]Problem) {
	report := func(message string) {
		*problems = append(*problems, Problem{"schema: " + message, schemaFix})
	}
	checkedNames := make(map[string]bool)
	checkName := func(kind, name string) {
		path := "components/" + kind + "/" + name
		if checkedNames[path] {
			return
		}
		checkedNames[path] = true
		if generatedName.MatchString(name) {
			report(path + " is a name generated by the schema converter, not a declared one.")
		} else if !componentName.MatchString(name) {
			report(path + " is not a valid OpenAPI component name.")
		}
	}
	if all {
		components := doc.get("components").object()
		for _, kind := range components.keys() {
			for _, name := range components.get(kind).object().keys() {
				checkName(kind, name)
			}
		}
	}
	visitedRefs := make(map[string]bool)
	var visit func(checkValue, string)
	var visitRef func(string, string)
	visitRef = func(ref, path string) {
		if !strings.HasPrefix(ref, "#") {
			return
		}
		if !strings.HasPrefix(ref, "#/") {
			report(fmt.Sprintf("%s refers to %s, which does not exist in the document.", path, ref))
			return
		}
		segments := strings.Split(ref[2:], "/")
		target := checkValue{doc}
		for i, segment := range segments {
			segments[i] = decodePointer.Replace(segment)
			var exists bool
			target, exists = target.resolve(segments[i])
			if !exists {
				report(fmt.Sprintf("%s refers to %s, which does not exist in the document.", path, ref))
				return
			}
		}
		if !all && !visitedRefs[ref] {
			visitedRefs[ref] = true
			if len(segments) >= 3 && segments[0] == "components" && segments[1] != "" && segments[2] != "" {
				checkName(segments[1], segments[2])
			}
			visit(target, ref)
		}
	}
	visit = func(value checkValue, path string) {
		if list := value.array(); list != nil {
			for index, child := range list {
				visit(child, path+"/"+strconv.Itoa(index))
			}
			return
		}
		obj := value.object()
		for _, key := range obj.keys() {
			child := obj.get(key)
			if ref, ok := child.data.(string); key == "$ref" && ok {
				visitRef(ref, path)
			} else {
				visit(child, path+"/"+encodePointer.Replace(key))
			}
		}
	}
	if all {
		visit(checkValue{doc}, "#")
		return
	}
	var lastPath string
	visitedPath := false
	for _, op := range operations {
		if !selected[op.name] {
			continue
		}
		pointer := "#/paths/" + encodePointer.Replace(op.path)
		if !visitedPath || op.path != lastPath {
			lastPath, visitedPath = op.path, true
			item := paths.get(op.path).object()
			visit(item.get("parameters"), pointer+"/parameters")
			if ref, ok := item.get("$ref").data.(string); ok {
				visitRef(ref, pointer)
			} else {
				visit(item.get("$ref"), pointer+"/$ref")
			}
		}
		visit(op.value, pointer+"/"+op.method)
	}
}

// Keep the document's object order: it determines which operation first claims
// a duplicate ID, as well as the order in which schema problems are reported.
type checkObject struct {
	order  []string
	fields map[string]checkValue
}

func (obj *checkObject) keys() []string {
	if obj == nil {
		return nil
	}
	return obj.order
}

func (obj *checkObject) get(key string) checkValue {
	if obj == nil {
		return checkValue{}
	}
	return obj.fields[key]
}

func (obj *checkObject) has(key string) bool {
	if obj == nil {
		return false
	}
	_, ok := obj.fields[key]
	return ok
}

type checkValue struct{ data any }

func (value checkValue) object() *checkObject {
	result, _ := value.data.(*checkObject)
	return result
}

func (value checkValue) array() []checkValue {
	result, _ := value.data.([]checkValue)
	return result
}

func (value checkValue) text() string {
	result, _ := value.data.(string)
	return result
}

func (value checkValue) truthy() bool {
	switch data := value.data.(type) {
	case nil:
		return false
	case string:
		return data != ""
	case bool:
		return data
	case json.Number:
		number, _ := data.Float64()
		return number != 0
	default:
		return true
	}
}

func (value checkValue) resolve(key string) (checkValue, bool) {
	if obj := value.object(); obj != nil {
		child, ok := obj.fields[key]
		return child, ok
	}
	if list := value.array(); list != nil {
		if key == "length" {
			return checkValue{len(list)}, true
		}
		index, err := strconv.Atoi(key)
		if err == nil && index >= 0 && index < len(list) && strconv.Itoa(index) == key {
			return list[index], true
		}
	}
	return checkValue{}, false
}

func decodeCheckDocument(body []byte) (*checkObject, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	value, err := readCheckValue(decoder)
	if err != nil {
		return nil, fmt.Errorf("decode OpenAPI document: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("decode OpenAPI document: unexpected trailing JSON")
		}
		return nil, fmt.Errorf("decode OpenAPI document: %w", err)
	}
	doc := value.object()
	if !strings.HasPrefix(doc.get("openapi").text(), "3.") {
		return nil, fmt.Errorf("expected an OpenAPI 3 document")
	}
	if doc.get("info").object().get("title").text() == "" {
		return nil, fmt.Errorf("missing OpenAPI document title")
	}
	return doc, nil
}

func readCheckValue(decoder *json.Decoder) (checkValue, error) {
	token, err := decoder.Token()
	if err != nil {
		return checkValue{}, err
	}
	switch token {
	case json.Delim('{'):
		obj := &checkObject{fields: make(map[string]checkValue)}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return checkValue{}, err
			}
			name := key.(string)
			child, err := readCheckValue(decoder)
			if err != nil {
				return checkValue{}, err
			}
			if !obj.has(name) {
				obj.order = append(obj.order, name)
			}
			obj.fields[name] = child
		}
		_, err := decoder.Token()
		return checkValue{obj}, err
	case json.Delim('['):
		list := []checkValue{}
		for decoder.More() {
			child, err := readCheckValue(decoder)
			if err != nil {
				return checkValue{}, err
			}
			list = append(list, child)
		}
		_, err := decoder.Token()
		return checkValue{list}, err
	default:
		return checkValue{token}, nil
	}
}
