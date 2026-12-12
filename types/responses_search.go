package types

import (
	"encoding/json"
	"strings"
)

// ResponsesSearchEvidence 只在同一工作内合并。工具声明可早于终态，
// num_requests 是独立的绝对计数，不能作为 output_item 的增量。
type ResponsesSearchEvidence struct {
	GA          bool `json:"ga,omitempty"`
	Preview     bool `json:"preview,omitempty"`
	NumRequests *int `json:"num_requests,omitempty"`
	Conflict    bool `json:"conflict,omitempty"`
}

func (e *ResponsesSearchEvidence) Merge(other ResponsesSearchEvidence) {
	e.GA = e.GA || other.GA
	e.Preview = e.Preview || other.Preview
	e.Conflict = e.Conflict || other.Conflict
	if other.NumRequests != nil {
		if e.NumRequests != nil && *e.NumRequests != *other.NumRequests {
			e.Conflict = true
		}
		e.NumRequests = other.NumRequests
	}
}

func (e *ResponsesSearchEvidence) Observe(response *OpenAIResponsesResponses, complete bool) {
	if response == nil {
		return
	}
	for _, tool := range response.Tools {
		kind := strings.TrimSpace(tool.Type)
		if kind == APIToolTypeWebSearch {
			e.GA = true
		} else if IsResponsesWebSearchToolType(kind) {
			e.Preview = true
		}
	}
	if !complete {
		return
	}
	switch strings.ToLower(strings.TrimSpace(response.Status)) {
	case ResponseStatusQueued, ResponseStatusInProgress:
		return
	}
	raw := response.rawFields["tool_usage"]
	for _, field := range []string{"web_search", "num_requests"} {
		if len(raw) == 0 {
			return
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			e.Conflict = true
			return
		}
		raw = fields[field]
	}
	if len(raw) == 0 {
		return
	}
	var count *int
	if json.Unmarshal(raw, &count) != nil || count == nil || *count < 0 {
		e.Conflict = true
		return
	}
	e.Merge(ResponsesSearchEvidence{NumRequests: count})
}
