package testjira

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	FullJQL    = "project = SYN ORDER BY key ASC"
	SubsetJQL  = "project = SYN AND key in (SYN-1, SYN-42) ORDER BY key ASC"
	EmptyJQL   = "project = EMPTY ORDER BY key ASC"
	UnicodeJQL = "summary ~ \"Қазақша 🐱 & spaces\" ORDER BY key ASC"
	InvalidJQL = "project ="
)

// LongJQL is deterministic and deliberately large enough to exercise POST search.
func LongJQL() string {
	return "summary ~ \"" + strings.Repeat("synthetic literal ", 384) + "\" ORDER BY key ASC"
}

type corpus struct {
	issues   []wireIssue
	byID     map[string]int
	byKey    map[string]int
	comments map[string][]map[string]any
}

type wireIssue struct {
	ID     string                     `json:"id"`
	Key    string                     `json:"key"`
	Fields map[string]json.RawMessage `json:"fields"`
}

func rawJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func generateCorpus(count int) corpus {
	c := corpus{
		issues:   make([]wireIssue, 0, count),
		byID:     make(map[string]int, count),
		byKey:    make(map[string]int, count),
		comments: make(map[string][]map[string]any),
	}
	for n := 1; n <= count; n++ {
		id := strconv.Itoa(10000 + n)
		key := "SYN-" + strconv.Itoa(n)
		fields := map[string]json.RawMessage{
			"summary":     rawJSON(fmt.Sprintf("Synthetic issue %03d", n)),
			"status":      rawJSON(map[string]any{"id": "1", "name": "Open"}),
			"assignee":    rawJSON(map[string]any{"name": fmt.Sprintf("agent%d", n%2), "key": fmt.Sprintf("agent-key-%d", n%2), "displayName": "Equal Display Name"}),
			"updated":     rawJSON("2026-09-07T00:00:00.000+0000"),
			"issuetype":   rawJSON(map[string]any{"id": "10000", "name": "Task"}),
			"priority":    rawJSON(map[string]any{"id": "3", "name": "Medium"}),
			"labels":      rawJSON([]string{"synthetic", fmt.Sprintf("batch-%d", n%3)}),
			"components":  rawJSON([]map[string]any{}),
			"fixVersions": rawJSON([]map[string]any{}),
		}
		if n == 1 {
			fields["description"] = rawJSON("Кириллица, Қазақша, emoji 🐱\nwiki *bold* and {{literal}}\n" + strings.Repeat("0123456789abcdef", 4096))
			fields["customfield_10000"] = rawJSON(nil)
			fields["customfield_10001"] = rawJSON(map[string]any{"nested": []any{"", 0, false, map[string]any{"present": true}}})
			fields["customfield_10002"] = json.RawMessage("9007199254740993")
		}
		if n == 42 {
			fields["description"] = rawJSON("")
			fields["issuelinks"] = rawJSON([]map[string]any{
				{"id": "90001", "type": map[string]any{"id": "10000", "name": "Relates", "inward": "relates to", "outward": "relates to"}, "outwardIssue": map[string]any{"id": "10043", "key": "SYN-43", "fields": map[string]any{"summary": "Synthetic issue 043"}}},
				{"id": "90002", "type": map[string]any{"id": "10001", "name": "Blocks", "inward": "is blocked by", "outward": "blocks"}, "inwardIssue": map[string]any{"id": "10041", "key": "SYN-41", "fields": map[string]any{"summary": "Synthetic issue 041"}}},
			})
			fields["attachment"] = rawJSON([]map[string]any{{"id": "70001", "filename": "metadata-only.txt", "size": 17, "mimeType": "text/plain", "created": "2026-09-07T00:00:00.000+0000", "author": map[string]any{"name": "agent0", "displayName": "Equal Display Name"}}})
			comments := make([]map[string]any, 0, 137)
			for i := 1; i <= 137; i++ {
				comments = append(comments, map[string]any{"id": strconv.Itoa(50000 + i), "body": fmt.Sprintf("Comment %03d — Қазақша 🐱\n{{literal}}", i), "author": map[string]any{"name": fmt.Sprintf("agent%d", i%2), "displayName": "Equal Display Name"}, "created": "2026-09-07T00:00:00.000+0000"})
			}
			c.comments[key] = comments
			c.comments[id] = comments
		}
		issue := wireIssue{ID: id, Key: key, Fields: fields}
		c.byID[id] = len(c.issues)
		c.byKey[key] = len(c.issues)
		c.issues = append(c.issues, issue)
	}
	return c
}

func (c corpus) digest() string {
	b, err := json.Marshal(c.issues)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (c corpus) find(id string) (wireIssue, bool) {
	i, ok := c.byKey[id]
	if !ok {
		i, ok = c.byID[id]
	}
	if !ok {
		return wireIssue{}, false
	}
	return c.issues[i], true
}

func projectIssue(issue wireIssue, fields []string) wireIssue {
	if len(fields) == 0 {
		return cloneIssue(issue)
	}
	projected := wireIssue{ID: issue.ID, Key: issue.Key, Fields: make(map[string]json.RawMessage, len(fields))}
	for _, field := range fields {
		if value, ok := issue.Fields[field]; ok {
			projected.Fields[field] = bytes.Clone(value)
		}
	}
	return projected
}

func cloneIssue(issue wireIssue) wireIssue {
	return projectIssue(issue, mapKeys(issue.Fields))
}

func mapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}
