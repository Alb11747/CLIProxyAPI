package codexappsmcp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// allowedMethods is the complete client-to-server surface. Anything else,
// including resources, prompts, completion and logging, is never forwarded.
var allowedMethods = map[string]bool{
	"initialize":                true,
	"notifications/initialized": true,
	"ping":                      true,
	"tools/list":                true,
	"tools/call":                true,
	"notifications/cancelled":   true,
}

// paramKeys lists the params members accepted per method. "_meta" is accepted
// and dropped. Other members are rejected rather than forwarded.
var paramKeys = map[string]map[string]ojson.Type{
	"initialize":                {"protocolVersion": ojson.String, "capabilities": ojson.JSON, "clientInfo": ojson.JSON, "_meta": ojson.JSON},
	"notifications/initialized": {"_meta": ojson.JSON},
	"ping":                      {"_meta": ojson.JSON},
	"tools/list":                {"cursor": ojson.String, "_meta": ojson.JSON},
	"tools/call":                {"name": ojson.String, "arguments": ojson.JSON, "_meta": ojson.JSON},
	"notifications/cancelled":   {"requestId": ojson.Null, "reason": ojson.String, "_meta": ojson.JSON},
}

// gatewayClientInfo replaces the caller's clientInfo upstream.
const gatewayClientInfo = `{"name":"cliproxyapi-codex-apps-mcp","version":"1.0.0"}`

type clientMessage struct {
	method string
	id     string // raw JSON id, empty for notifications
	params ojson.Result
}

func (m clientMessage) isRequest() bool { return m.id != "" }

// parseClientMessage strictly parses one JSON-RPC message. Duplicate keys
// (compared case-insensitively), unknown members and batches are rejected so
// the proxy and upstream cannot read the same bytes differently; the
// forwarded body is always re-encoded from the parsed values.
func parseClientMessage(body []byte) (clientMessage, error) {
	var msg clientMessage
	if !json.Valid(body) {
		return msg, errors.New("invalid JSON")
	}
	root := ojson.ParseBytes(body)
	if root.IsArray() {
		return msg, errors.New("JSON-RPC batches are not supported")
	}
	members, err := uniqueMembers(root)
	if err != nil {
		return msg, err
	}
	for key := range members {
		switch key {
		case "jsonrpc", "id", "method", "params":
		default:
			return msg, fmt.Errorf("unsupported member %q", key)
		}
	}
	if v := members["jsonrpc"]; v.Type != ojson.String || v.String() != "2.0" {
		return msg, errors.New("jsonrpc must be \"2.0\"")
	}
	method := members["method"]
	if method.Type != ojson.String || method.String() == "" {
		// Client responses to server requests are not accepted.
		return msg, errors.New("method is required")
	}
	msg.method = method.String()
	id, hasID := members["id"]
	notification := strings.HasPrefix(msg.method, "notifications/")
	switch {
	case notification && hasID:
		return msg, errors.New("notifications must not have an id")
	case !notification && !hasID:
		return msg, errors.New("requests must have an id")
	case hasID && id.Type != ojson.String && id.Type != ojson.Number:
		return msg, errors.New("id must be a string or number")
	}
	if hasID {
		msg.id = strings.TrimSpace(id.Raw)
	}
	if params, ok := members["params"]; ok {
		if !params.IsObject() {
			return msg, errors.New("params must be an object")
		}
		msg.params = params
	}
	allowed, known := paramKeys[msg.method]
	if !known {
		// Unknown methods are answered by the allowlist check.
		return msg, nil
	}
	if msg.params.Exists() {
		paramMembers, errParams := uniqueMembers(msg.params)
		if errParams != nil {
			return msg, errParams
		}
		for key, value := range paramMembers {
			want, ok := allowed[key]
			if !ok {
				return msg, fmt.Errorf("unsupported params member %q", key)
			}
			if !typeMatches(want, value) {
				return msg, fmt.Errorf("params.%s has the wrong type", key)
			}
		}
	}
	if msg.method == "tools/call" && msg.params.Get("name").String() == "" {
		return msg, errors.New("params.name is required")
	}
	return msg, nil
}

// typeMatches checks a params member. ojson.JSON means an object; ojson.Null
// marks requestId, which may be a string or number.
func typeMatches(want ojson.Type, v ojson.Result) bool {
	switch want {
	case ojson.JSON:
		return v.IsObject()
	case ojson.Null:
		return v.Type == ojson.String || v.Type == ojson.Number
	default:
		return v.Type == want
	}
}

// uniqueMembers returns an object's members and rejects duplicate keys,
// including keys that differ only in letter case.
func uniqueMembers(obj ojson.Result) (map[string]ojson.Result, error) {
	if !obj.IsObject() {
		return nil, errors.New("expected a JSON object")
	}
	members := make(map[string]ojson.Result)
	seen := make(map[string]struct{})
	var err error
	obj.ForEach(func(key, value ojson.Result) bool {
		name := key.String()
		folded := strings.ToLower(name)
		if _, dup := seen[folded]; dup {
			err = fmt.Errorf("duplicate member %q", name)
			return false
		}
		seen[folded] = struct{}{}
		members[name] = value
		return true
	})
	return members, err
}

// reencode builds the upstream body from validated fields only.
func (m clientMessage) reencode() ([]byte, error) {
	doc := ojson.NewDocString(`{"jsonrpc":"2.0"}`)
	if m.id != "" {
		if err := doc.SetRaw("id", m.id); err != nil {
			return nil, err
		}
	}
	if err := doc.Set("method", m.method); err != nil {
		return nil, err
	}
	p := m.params
	var err error
	switch m.method {
	case "initialize":
		err = firstErr(
			doc.Set("params.protocolVersion", p.Get("protocolVersion").String()),
			// Clearing capabilities stops the server from sending elicitation,
			// sampling or roots requests the gateway would have to refuse.
			doc.SetRaw("params.capabilities", "{}"),
			doc.SetRaw("params.clientInfo", gatewayClientInfo),
		)
	case "tools/list":
		// An empty cursor means the first page, so it is dropped and the
		// response replaces the session's tool set.
		if cursor := p.Get("cursor").String(); cursor != "" {
			err = doc.Set("params.cursor", cursor)
		}
	case "tools/call":
		arguments := "{}"
		if args := p.Get("arguments"); args.Exists() {
			arguments = args.Raw
		}
		err = firstErr(
			doc.Set("params.name", p.Get("name").String()),
			doc.SetRaw("params.arguments", arguments),
		)
	case "notifications/cancelled":
		requestID := p.Get("requestId")
		if !requestID.Exists() {
			return nil, errors.New("params.requestId is required")
		}
		err = doc.SetRaw("params.requestId", requestID.Raw)
		if err == nil {
			if reason := p.Get("reason"); reason.Exists() {
				err = doc.Set("params.reason", reason.String())
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return doc.Bytes(), nil
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// readResponseMessage returns the JSON-RPC response for id from a JSON or SSE
// body. Server requests and notifications in an SSE body are dropped. An SSE
// body is read incrementally and abandoned as soon as the matching response
// arrives, because the server may keep the stream open afterwards. Reads stop
// at maxResponseBytes in total; the caller's context deadline bounds time.
func readResponseMessage(resp *http.Response, id string) ([]byte, error) {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, errors.New("missing or invalid content type")
	}
	limited := &io.LimitedReader{R: resp.Body, N: maxResponseBytes + 1}
	switch mediaType {
	case "application/json":
		body, errRead := io.ReadAll(limited)
		if errRead != nil {
			return nil, errRead
		}
		if len(body) > maxResponseBytes {
			return nil, errors.New("response too large")
		}
		if isResponseFor(body, id) {
			return body, nil
		}
		return nil, errors.New("no JSON-RPC response for the request")
	case "text/event-stream":
		var found []byte
		errScan := forEachSSEData(limited, func(data []byte) bool {
			if isResponseFor(data, id) {
				found = data
				return false
			}
			return true
		})
		if found != nil {
			return found, nil
		}
		if limited.N <= 0 {
			return nil, errors.New("response too large")
		}
		if errScan != nil {
			return nil, errScan
		}
		return nil, errors.New("no JSON-RPC response for the request")
	default:
		return nil, fmt.Errorf("unsupported content type %q", mediaType)
	}
}

// forEachSSEData yields the joined data lines of each SSE event as soon as the
// event's terminating blank line is read. It stops when fn returns false.
func forEachSSEData(r io.Reader, fn func(data []byte) bool) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxResponseBytes)
	var data [][]byte
	flush := func() bool {
		if len(data) == 0 {
			return true
		}
		joined := bytes.Join(data, []byte("\n"))
		data = nil
		return fn(joined)
	}
	for scanner.Scan() {
		line := bytes.TrimRight(scanner.Bytes(), "\r")
		if len(line) == 0 {
			if !flush() {
				return nil
			}
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			value := bytes.TrimPrefix(line[len("data:"):], []byte(" "))
			data = append(data, append([]byte(nil), value...))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	flush()
	return nil
}

// isResponseFor reports whether raw is a single JSON-RPC response object for
// id with exactly one of result or error.
func isResponseFor(raw []byte, id string) bool {
	if !json.Valid(raw) {
		return false
	}
	root := ojson.ParseBytes(raw)
	members, err := uniqueMembers(root)
	if err != nil {
		return false
	}
	if _, hasMethod := members["method"]; hasMethod {
		return false
	}
	_, hasResult := members["result"]
	_, hasError := members["error"]
	if hasResult == hasError {
		return false
	}
	got, ok := members["id"]
	if !ok {
		return false
	}
	want := ojson.Parse(id)
	return got.Type == want.Type && got.String() == want.String()
}

// rebuildResponse re-encodes a response with only id and result or error.
func rebuildResponse(raw []byte) ([]byte, error) {
	root := ojson.ParseBytes(raw)
	doc := ojson.NewDocString(`{"jsonrpc":"2.0"}`)
	if err := doc.SetRaw("id", root.Get("id").Raw); err != nil {
		return nil, err
	}
	if result := root.Get("result"); result.Exists() {
		if err := doc.SetRaw("result", result.Raw); err != nil {
			return nil, err
		}
		return doc.Bytes(), nil
	}
	errObj := root.Get("error")
	if !errObj.IsObject() {
		return nil, errors.New("error must be an object")
	}
	if err := doc.SetRaw("error", errObj.Raw); err != nil {
		return nil, err
	}
	return doc.Bytes(), nil
}

// filterInitialize keeps only the tools capability and server identity.
func filterInitialize(raw []byte) ([]byte, error) {
	root := ojson.ParseBytes(raw)
	result := root.Get("result")
	if !result.Exists() {
		return rebuildResponse(raw)
	}
	if !result.IsObject() {
		return nil, errors.New("initialize result must be an object")
	}
	doc := ojson.NewDocString(`{"jsonrpc":"2.0","result":{"capabilities":{}}}`)
	err := firstErr(
		doc.SetRaw("id", root.Get("id").Raw),
		doc.Set("result.protocolVersion", result.Get("protocolVersion").String()),
	)
	if err == nil && result.Get("capabilities.tools").Exists() {
		// listChanged is dropped: the gateway offers no server-initiated stream.
		err = doc.SetRaw("result.capabilities.tools", "{}")
	}
	if err == nil {
		if info := result.Get("serverInfo"); info.IsObject() {
			err = firstErr(
				doc.Set("result.serverInfo.name", info.Get("name").String()),
				doc.Set("result.serverInfo.version", info.Get("version").String()),
			)
		}
	}
	if err == nil {
		if instructions := result.Get("instructions"); instructions.Type == ojson.String {
			err = doc.Set("result.instructions", instructions.String())
		}
	}
	if err != nil {
		return nil, err
	}
	return doc.Bytes(), nil
}

// filterToolsList keeps tools that the binding allows and that upstream marks
// readOnlyHint=true, and returns their names.
func filterToolsList(raw []byte, allowed []string) ([]byte, []string, error) {
	root := ojson.ParseBytes(raw)
	result := root.Get("result")
	if !result.Exists() {
		out, err := rebuildResponse(raw)
		return out, nil, err
	}
	tools := result.Get("tools")
	if !tools.IsArray() {
		return nil, nil, errors.New("tools/list result must contain a tools array")
	}
	var kept []string
	var names []string
	for _, tool := range tools.Array() {
		name := tool.Get("name")
		if !tool.IsObject() || name.Type != ojson.String {
			continue
		}
		if !contains(allowed, name.String()) || tool.Get("annotations.readOnlyHint").Type != ojson.True {
			continue
		}
		kept = append(kept, tool.Raw)
		names = append(names, name.String())
	}
	doc := ojson.NewDocString(`{"jsonrpc":"2.0"}`)
	err := firstErr(
		doc.SetRaw("id", root.Get("id").Raw),
		doc.SetRaw("result.tools", "["+strings.Join(kept, ",")+"]"),
	)
	if err == nil {
		if cursor := result.Get("nextCursor"); cursor.Type == ojson.String {
			err = doc.Set("result.nextCursor", cursor.String())
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return doc.Bytes(), names, nil
}
