// Package change coordinates one approved Jira operation and its durable receipt.
package change

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/avitamin/go-jiractl/contracts"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/google/jsonschema-go/jsonschema"
)

const planV1 = "jiractl.plan.v1"
const planV2 = "jiractl.plan.v2"
const planV3 = "jiractl.plan.v3"
const commentFirst = "comment_first"

type continuation struct {
	Ref       string `json:"plan_ref"`
	CommentID string `json:"comment_id"`
}

type policyRule struct {
	HandoffMode string   `json:"handoff_mode,omitempty"`
	Operation   string   `json:"operation"`
	From        string   `json:"from_status_id"`
	Transition  string   `json:"transition_id"`
	To          string   `json:"to_status_id"`
	Risk        string   `json:"risk"`
	Handoff     bool     `json:"handoff"`
	RequireMR   bool     `json:"require_merge_request_url"`
	TakeWork    bool     `json:"take_work,omitempty"`
	IssueTypes  []string `json:"issue_type_ids,omitempty"`
}

const MaxInput = 1 << 20

type Plan struct {
	Ref     string  `json:"plan_ref"`
	Digest  string  `json:"digest"`
	Payload Payload `json:"payload"`
}

type Payload struct {
	Steps       []string       `json:"steps,omitempty"`
	Resume      *continuation  `json:"resume,omitempty"`
	Version     string         `json:"schema_version"`
	Operation   string         `json:"operation"`
	Risk        string         `json:"risk"`
	ProjectID   string         `json:"project_id"`
	BaseURL     string         `json:"base_url"`
	Principal   string         `json:"principal"`
	Profile     string         `json:"profile"`
	Created     time.Time      `json:"created_at"`
	Expires     time.Time      `json:"expires_at"`
	Input       map[string]any `json:"input"`
	Expected    map[string]any `json:"expected_state"`
	Rules       []policyRule   `json:"rules,omitempty"`
	Concurrency string         `json:"concurrency_guarantee"`
}

func invalid(message string) error { return domain.Failure("VALIDATION_FAILED", message, 2) }
func denied(message string) error  { return domain.Failure("POLICY_DENIED", message, 12) }
func stale(message string) error   { return domain.Failure("PRECONDITION_FAILED", message, 7) }

func ParseInput(op string, raw []byte) (map[string]any, error) {
	return parseVersionInput(planV2, op, raw)
}

func parseVersionInput(version, op string, raw []byte) (map[string]any, error) {
	schemas := map[string]string{"issue.update": "update-input", "comment.add": "comment-input", "issue.transition": "transition-input"}
	name, ok := schemas[op]
	if !ok {
		return nil, invalid("supported operations: issue.update (summary, description), comment.add, issue.transition")
	}
	if len(raw) > MaxInput || !utf8.Valid(raw) || !validEscapedUnicode(raw) {
		return nil, invalid("input must be UTF-8 JSON up to 1 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := readValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err = dec.Token(); err != io.EOF {
		return nil, invalid("expected exactly one input object")
	}
	input, ok := value.(map[string]any)
	if !ok {
		return nil, invalid("expected a JSON object")
	}
	if version == planV1 && op != "comment.add" {
		name += "-v1"
	}
	schemaBytes, err := contracts.Files.ReadFile(name + ".schema.json")
	if err != nil {
		return nil, err
	}
	var spec jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &spec); err != nil {
		return nil, err
	}
	validator, err := spec.Resolve(nil)
	if err != nil {
		return nil, err
	}
	// Validation needs JSON string/number types. Keep the original numeric
	// literals in the plan so that sending it cannot round a Jira field value.
	var typed any
	if json.Unmarshal(raw, &typed) != nil || validator.Validate(typed) != nil {
		return nil, invalid("input does not match " + name + ".schema.json")
	}
	return input, nil
}

// encoding/json replaces unpaired UTF-16 surrogates with U+FFFD. Reject
// such input so that the saved Jira text is exactly what the caller supplied.
func validEscapedUnicode(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) || raw[i] != 'u' {
			continue
		}
		if i+5 > len(raw) {
			return false
		}
		first, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if first < 0xd800 || first > 0xdfff {
			continue
		}
		if first > 0xdbff || i+7 > len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		second, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if err != nil || second < 0xdc00 || second > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func readValue(d *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, invalid("JSON nesting exceeds the input limit")
	}
	t, err := d.Token()
	if err != nil {
		return nil, invalid("invalid JSON input")
	}
	switch t {
	case json.Delim('{'):
		m := map[string]any{}
		for d.More() {
			key, err := d.Token()
			k, ok := key.(string)
			if err != nil || !ok {
				return nil, invalid("invalid object key")
			}
			if _, exists := m[k]; exists {
				return nil, invalid("duplicate object key")
			}
			v, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			m[k] = v
		}
		if _, err = d.Token(); err != nil {
			return nil, invalid("unterminated object")
		}
		return m, nil
	case json.Delim('['):
		a := []any{}
		for d.More() {
			v, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		if _, err = d.Token(); err != nil {
			return nil, invalid("unterminated array")
		}
		return a, nil
	default:
		return t, nil
	}
}

// canonical emits sorted UTF-8 JSON without Go's HTML/JavaScript escaping.
// Numbers retain their JSON spelling to avoid lossy float64 conversions.
func canonical(value any) ([]byte, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var tree any
	if err = d.Decode(&tree); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	writeCanonical(&out, tree)
	return out.Bytes(), nil
}

func writeCanonical(out *bytes.Buffer, v any) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			writeString(out, k)
			out.WriteByte(':')
			writeCanonical(out, t[k])
		}
		out.WriteByte('}')
	case []any:
		out.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				out.WriteByte(',')
			}
			writeCanonical(out, item)
		}
		out.WriteByte(']')
	case string:
		writeString(out, t)
	case json.Number:
		out.WriteString(t.String())
	case bool:
		out.WriteString(strconv.FormatBool(t))
	case nil:
		out.WriteString("null")
	}
}

func writeString(out *bytes.Buffer, s string) {
	const digits = "0123456789abcdef"
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(digits[r>>4])
				out.WriteByte(digits[r&15])
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}

func (p Plan) hash() (string, error) {
	b, err := canonical(p.Payload)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func (p Plan) message() []byte {
	return []byte("jiractl.approval.v1\n" + p.Ref + "\n" + p.Digest)
}

func str(m map[string]any, key string) string { s, _ := m[key].(string); return s }

func writeReviewLines(b *strings.Builder, prefix, text string) {
	for _, line := range strings.Split(text, "\n") {
		b.WriteString(prefix + strconv.QuoteToGraphic(line) + "\n")
	}
}

// ownershipSummary describes the side effect even for low plans without a TTY.
func (p Plan) ownershipSummary() string {
	state := p.Payload.Expected
	owner, tracked := state["assignee_after"].(map[string]any)
	if !tracked {
		return ""
	}
	name := str(owner, "name")
	if name == "" {
		name = str(owner, "key")
	}
	if state["assignee_before"] == nil {
		return fmt.Sprintf("Assign unassigned issue to current Jira user %q", name)
	}
	return fmt.Sprintf("Keep current Jira user %q as assignee", name)
}

func (p Plan) commentWarning() string {
	if p.Payload.Version != planV3 && p.handoffComment() != nil && p.Payload.Expected["comment_add_listed_on_screen"] != true {
		return "Transition metadata does not list the comment field. Jira may change status without saving the comment."
	}
	return ""
}

func (p Plan) preview() ([]byte, error) {
	// Quote all untrusted strings, including terminal escape and bidi controls.
	// Signed text and metadata are shown in full, independently of stdout budget.
	raw, err := json.MarshalIndent(p.Payload, "", "  ")
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("Plan " + p.Ref + "  SHA-256 " + p.Digest + "\n")
	b.WriteString("Jira " + strconv.QuoteToGraphic(p.Payload.BaseURL) + "  issue " + strconv.QuoteToGraphic(str(p.Payload.Expected, "issue_key")) +
		"  operation " + p.Payload.Operation + "  risk " + p.Payload.Risk + "\n")
	fields, _ := p.Payload.Input["fields"].(map[string]any)
	for _, field := range []string{"summary", "description"} {
		next, ok := fields[field]
		if !ok {
			continue
		}
		for _, line := range []struct {
			prefix string
			value  any
		}{{"-", p.Payload.Expected[field]}, {"+", next}} {
			b.WriteString(line.prefix + " " + field + ":\n")
			if v, ok := line.value.(string); ok {
				writeReviewLines(&b, line.prefix+" ", v)
			} else {
				b.WriteString(line.prefix + " null\n")
			}
		}
	}
	switch p.Payload.Operation {
	case "comment.add":
		writeCommentPreview(&b, p.Payload.Input)
	case "issue.transition":
		state := p.Payload.Expected
		if summary := p.ownershipSummary(); summary != "" {
			b.WriteString(summary + "\n")
		}
		fmt.Fprintf(&b, "From %q (%q) via %q (%q) to %q (%q)\n",
			str(state, "from_status_name"), str(state, "from_status_id"), str(state, "transition_name"),
			str(p.Payload.Input, "transition_id"), str(state, "to_status_name"), str(state, "to_status_id"))
		fields, _ := p.Payload.Input["fields"].(map[string]any)
		if len(fields) == 0 {
			b.WriteString("Required fields: none\n")
		} else {
			values, err := json.MarshalIndent(fields, "", "  ")
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&b, "Required fields:\n%s\n", values)
		}
		if mr, ok := p.Payload.Input["merge_request_url"].(string); ok {
			fmt.Fprintf(&b, "GitLab merge request reported by agent: %q\n", mr)
		}
		if handoff, ok := p.Payload.Input["handoff"].(map[string]any); ok {
			if p.Payload.Version == planV3 {
				if r := p.Payload.Resume; r != nil {
					fmt.Fprintf(&b, "comment_first: reuse verified comment %q from %q. Only the transition will be sent.\n", r.CommentID, r.Ref)
				} else {
					b.WriteString("comment_first: publish and verify the comment, then send the transition separately. The comment can remain if the transition fails.\n")
				}
			}
			fmt.Fprintf(&b, "Deployment reported by agent: environment %q, version %q, URL %q\n",
				str(handoff, "environment"), str(handoff, "version"), str(handoff, "deployment_url"))
			if comment, ok := handoff["comment"].(map[string]any); ok {
				if warning := p.commentWarning(); warning != "" {
					b.WriteString("WARNING: " + warning + "\n")
				}
				writeCommentPreview(&b, comment)
			} else {
				fmt.Fprintf(&b, "Published Jira comment %q checked by jiractl:\n", str(state, "comment_id"))
				writeReviewLines(&b, "  ", str(state, "comment_body"))
			}
		}
	}
	b.WriteString("Plan payload:\n")
	for _, r := range string(raw) {
		if r == '\n' || strconv.IsGraphic(r) {
			b.WriteRune(r)
		} else {
			q := strconv.QuoteRuneToGraphic(r)
			b.WriteString(q[1 : len(q)-1])
		}
	}
	b.WriteString("\n")
	return []byte(b.String()), nil
}

func writeCommentPreview(b *strings.Builder, input map[string]any) {
	b.WriteString("Comment visibility: ")
	if visibility, ok := input["visibility"].(map[string]any); ok {
		b.WriteString(str(visibility, "type") + " " + strconv.QuoteToGraphic(str(visibility, "value")) + "\n")
	} else {
		b.WriteString("issue default (no additional group or role restriction)\n")
	}
	b.WriteString("Comment body:\n")
	writeReviewLines(b, "  ", str(input, "body"))
}
