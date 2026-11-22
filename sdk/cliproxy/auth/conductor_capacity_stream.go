package auth

import (
	"bytes"

	"github.com/tidwall/gjson"
)

// ClaudeExecutor emits native SSE one complete frame at a time. A comment,
// ping, or an empty message_start can precede an overload without delivering
// model output. Other frames commit the attempt.
func inspectClaudeCapacityEvent(chunk []byte) (bool, *Error) {
	var event []byte
	var data [][]byte
	for _, line := range bytes.Split(chunk, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		if value, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			if event != nil {
				return false, nil
			}
			event = bytes.TrimSpace(value)
		} else if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(data, bytes.TrimSpace(value))
		} else {
			return false, nil
		}
	}
	if len(data) == 0 {
		return event == nil, nil
	}
	payload := bytes.Join(data, []byte{'\n'})
	if !gjson.ValidBytes(payload) {
		return false, nil
	}
	frame := gjson.ParseBytes(payload)
	kind := frame.Get("type").String()
	if event != nil && string(event) != kind {
		return false, nil
	}
	switch kind {
	case "error":
		if frame.Get("error.type").String() == "overloaded_error" {
			return false, &Error{HTTPStatus: 529, Message: string(payload), Retryable: true}
		}
	case "ping":
		return true, nil
	case "message_start":
		content := frame.Get("message.content")
		return content.IsArray() && len(content.Array()) == 0, nil
	}
	return false, nil
}
