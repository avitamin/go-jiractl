// Package fixtures provides deterministic, synthetic Jira-shaped records for tests.
package fixtures

import "encoding/json"

// Issues returns count synthetic Jira source issues. The returned maps are safe
// to mutate by the caller; each invocation constructs a fresh corpus.
func Issues(count int) []map[string]any {
	if count <= 0 {
		return []map[string]any{}
	}
	issues := make([]map[string]any, count)
	for i := 0; i < count; i++ {
		id := 10001 + i
		key := "SYN-" + itoa(i+1)
		description := "Synthetic description for " + key
		if i == 0 {
			description = "Длинное синтетическое описание для проверки Unicode: " + repeat("ёжик🙂", 256)
		}
		var assignee any = map[string]any{"name": "synthetic-user", "key": "syn-user"}
		if i%3 == 0 {
			assignee = nil
		}
		issues[i] = map[string]any{
			"id":  itoa(id),
			"key": key,
			"fields": map[string]any{
				"summary":           "Synthetic issue " + key,
				"description":       map[string]any{"format": "plain", "text": description},
				"status":            map[string]any{"id": "1", "name": "Open"},
				"assignee":          assignee,
				"updated":           "2026-01-02T03:04:05.000+0000",
				"issuetype":         map[string]any{"id": "10001", "name": "Task"},
				"priority":          map[string]any{"id": "3", "name": "Medium"},
				"labels":            []any{"synthetic", "fixture"},
				"components":        []any{map[string]any{"id": "10", "name": "Synthetic"}},
				"fixVersions":       []any{map[string]any{"id": "20", "name": "v0.1"}},
				"issuelinks":        []any{map[string]any{"id": "30001", "type": "blocks", "direction": "outward", "issue": map[string]any{"id": "10002", "key": "SYN-2"}}},
				"attachment":        []any{map[string]any{"id": "40001", "filename": "synthetic.txt", "size": 42, "mimeType": "text/plain"}},
				"comment":           map[string]any{"total": 2, "comments": Comments(key, 2)},
				"customfield_10001": json.Number("90071992547409931234567890"),
			},
		}
	}
	return issues
}

// Comments returns count deterministic synthetic comment records for issue.
func Comments(issue string, count int) []map[string]any {
	if count <= 0 {
		return []map[string]any{}
	}
	comments := make([]map[string]any, count)
	for i := range comments {
		comments[i] = map[string]any{
			"id":      "c-" + issue + "-" + itoa(i+1),
			"author":  map[string]any{"name": "synthetic-user", "key": "syn-user"},
			"body":    "Synthetic comment " + itoa(i+1) + " for " + issue,
			"created": "2026-01-02T03:04:05.000+0000",
			"updated": "2026-01-02T03:04:05.000+0000",
		}
	}
	return comments
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	buf := [20]byte{}
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[pos:])
}

func repeat(s string, count int) string {
	out := ""
	for i := 0; i < count; i++ {
		out += s
	}
	return out
}
