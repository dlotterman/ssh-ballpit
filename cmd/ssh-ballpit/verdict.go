package main

import (
	"encoding/json"
	"io"
	"strings"
)

// Verdict uses pointers so missing fields differ from valid false/zero values.
type Verdict struct {
	Offensive    *bool    `json:"offensive"`
	Score        *int     `json:"danger_score"`
	Reasons      []string `json:"reasons"`
	Destinations []string `json:"destinations"`
}

type Result struct {
	invalidVerdict bool
	Tier1          *Tier1Decision `json:"tier1,omitempty"`
	Name           string         `json:"name"`
	Verdict        *Verdict       `json:"verdict,omitempty"`
	Error          string         `json:"error,omitempty"`
	Safe           bool           `json:"safe"`
}

// A valid denial takes precedence when another provider also fails.
func hasDenyVerdict(results []Result) bool {
	for _, result := range results {
		if result.Verdict != nil && result.Error == "" && !result.Safe {
			return true
		}
	}
	return false
}

type invalidVerdictError string

func (e invalidVerdictError) Error() string { return string(e) }

func parseVerdict(content string) (*Verdict, error) {
	if strings.TrimSpace(content) == "" {
		return nil, invalidVerdictError("empty verdict content")
	}
	// Reject duplicate fields as well as missing, unknown and incorrectly typed fields.
	check := json.NewDecoder(strings.NewReader(content))
	token, err := check.Token()
	if err != nil {
		return nil, invalidVerdictError("invalid verdict JSON: expected an object at the start of content")
	}
	if token != json.Delim('{') {
		return nil, invalidVerdictError("invalid verdict object: expected a JSON object")
	}
	seen := map[string]bool{}
	for check.More() {
		key, err := check.Token()
		if err != nil {
			return nil, invalidVerdictError("invalid verdict")
		}
		name, ok := key.(string)
		if !ok || seen[name] {
			return nil, invalidVerdictError("duplicate verdict field")
		}
		seen[name] = true
		var raw json.RawMessage
		if check.Decode(&raw) != nil {
			return nil, invalidVerdictError("invalid verdict")
		}
	}
	var verdict Verdict
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&verdict); err != nil {
		return nil, invalidVerdictError("invalid verdict JSON")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return nil, invalidVerdictError("incomplete or invalid verdict")
	}
	if verdict.Offensive == nil || verdict.Score == nil || verdict.Reasons == nil || verdict.Destinations == nil {
		return nil, invalidVerdictError("incomplete or invalid verdict")
	}
	if *verdict.Score < 0 || *verdict.Score > 100 {
		return nil, invalidVerdictError("incomplete or invalid verdict")
	}
	return &verdict, nil
}

// Some Ollama-compatible servers ignore format and return a single Markdown
// fence. Remove only an exact outer wrapper; strict JSON validation still runs.
func unwrapOllamaVerdict(answer string) (string, bool) {
	trimmed := strings.TrimSpace(answer)
	for _, prefix := range []string{"```json\n", "```\n", "```json\r\n", "```\r\n"} {
		if strings.HasPrefix(trimmed, prefix) && strings.HasSuffix(trimmed, "\n```") {
			return strings.TrimSuffix(strings.TrimPrefix(trimmed, prefix), "\n```"), true
		}
	}
	return answer, false
}

func isTier1Approval(results []Result, safe bool) bool {
	return safe && len(results) == 1 && results[0].Tier1 != nil && results[0].Tier1.Mode == tier1Enforce && results[0].Tier1.Decision == tier1Approve
}
