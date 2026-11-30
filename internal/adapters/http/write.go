package http

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math"
	stdhttp "net/http"
	"net/url"
	"os"
	"path"
	"reflect"
	"regexp"
	"strings"

	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
)

// NewWriteClient constructs the guarded Jira Data Center transport. Its trust
// store contains only the explicitly supplied roots; host proxy and certificate
// environment variables cannot affect this client.
func NewWriteClient(profile config.Profile, caPEM []byte) (*Client, error) {
	base, err := validateBaseURL(profile.BaseURL)
	if err != nil {
		return nil, err
	}
	if profile.Deployment != "server_dc" {
		return nil, domain.Failure("PRECONDITION_FAILED", "write transport requires a server_dc profile", 7)
	}
	if profile.PATEnv == "" {
		return nil, domain.Failure("PRECONDITION_FAILED", "PAT environment variable is not configured", 7)
	}
	pat, ok := os.LookupEnv(profile.PATEnv)
	if !ok || strings.TrimSpace(pat) == "" {
		return nil, domain.Failure("AUTHENTICATION_FAILED", "PAT is unavailable", 3)
	}
	roots := x509.NewCertPool()
	if len(caPEM) == 0 || !roots.AppendCertsFromPEM(caPEM) {
		return nil, domain.Failure("PRECONDITION_FAILED", "write trust roots are missing or invalid", 7)
	}
	transport := &stdhttp.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
		},
	}
	hc := &stdhttp.Client{Transport: transport, CheckRedirect: rejectRedirect}
	client := newClient(base, hc, pat)
	client.writeCapable = true
	return client, nil
}

func rejectRedirect(*stdhttp.Request, []*stdhttp.Request) error { return stdhttp.ErrUseLastResponse }

type issueObservation struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Fields struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		Status struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"status"`
		Description json.RawMessage `json:"description"`
	} `json:"fields"`
}

type fieldMetadata struct {
	Required      bool        `json:"required"`
	Schema        fieldSchema `json:"schema"`
	Operations    []string    `json:"operations"`
	AllowedValues []any       `json:"allowedValues"`
}

func (f *fieldMetadata) UnmarshalJSON(data []byte) error {
	var wire struct {
		Required      *bool           `json:"required"`
		Schema        fieldSchema     `json:"schema"`
		Operations    []string        `json:"operations"`
		AllowedValues json.RawMessage `json:"allowedValues"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Required == nil {
		return errors.New("Jira field metadata omitted its required flag")
	}
	*f = fieldMetadata{Required: *wire.Required, Schema: wire.Schema, Operations: wire.Operations}
	if wire.AllowedValues != nil {
		decoder := json.NewDecoder(bytes.NewReader(wire.AllowedValues))
		decoder.UseNumber()
		if err := decoder.Decode(&f.AllowedValues); err != nil {
			return err
		}
		// Absent means unrestricted. An explicitly empty or null list supplies no choices.
		if f.AllowedValues == nil {
			f.AllowedValues = []any{}
		}
	}
	return nil
}

type fieldSchema struct {
	Type  string `json:"type"`
	Items string `json:"items"`
}

type editMetadata struct {
	Fields map[string]fieldMetadata `json:"fields"`
}

type transitionOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	To   struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"to"`
	Fields map[string]fieldMetadata `json:"fields"`
}

type transitionMetadata struct {
	Transitions []transitionOption `json:"transitions"`
}

type jiraComment struct {
	ID         string         `json:"id"`
	Body       string         `json:"body"`
	Visibility map[string]any `json:"visibility"`
}

// ChangeMetadata returns only edit or transition metadata from fixed Jira v2
// read routes. Read retains the safe bounded retry policy.
func (c *Client) ChangeMetadata(ctx context.Context, kind, issue string, out any) error {
	if !safeIdentifier(issue) {
		return domain.Failure("INVALID_ARGUMENT", "issue id is invalid", 2)
	}
	switch kind {
	case "edit":
		return c.Read(ctx, "editmeta", issue, nil, nil, out)
	case "transitions":
		return c.Read(ctx, "transitions", issue, url.Values{"expand": {"transitions.fields"}}, nil, out)
	default:
		return domain.Failure("INVALID_ARGUMENT", "metadata kind must be edit or transitions", 2)
	}
}

// Observe reads and validates the target state required for a guarded change.
func (c *Client) Observe(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
	switch op {
	case "comment.add":
		if err := validateCommentInput(input); err != nil {
			return nil, err
		}
	case "issue.update":
		if _, err := updateDescription(input); err != nil {
			return nil, err
		}
	case "issue.transition":
		if _, _, _, err := transitionInput(input); err != nil {
			return nil, err
		}
	default:
		return nil, domain.Failure("UNSUPPORTED_CAPABILITY", "write operation is not allowlisted", 6)
	}
	issue, err := inputIssue(input)
	if err != nil {
		return nil, err
	}
	var current issueObservation
	fields := "project"
	switch op {
	case "issue.update":
		fields += ",description"
	case "issue.transition":
		fields += ",status"
	}
	query := url.Values{"fields": {fields}}
	if err := c.Read(ctx, "issue", issue, query, nil, &current); err != nil {
		return nil, err
	}
	if current.ID == "" || current.Key == "" || current.Fields.Project.ID == "" {
		return nil, domain.Failure("TRANSPORT_FAILED", "Jira issue identity is incomplete", 8)
	}
	observed := map[string]any{
		"issue_id": current.ID, "issue_key": current.Key, "project_id": current.Fields.Project.ID,
	}

	switch op {
	case "comment.add":
		visibility, _ := input["visibility"].(map[string]any)
		if err := c.validateRequestedVisibility(ctx, current.Fields.Project.ID, visibility); err != nil {
			return nil, err
		}
		observed["comment_body"] = input["body"]
		observed["comment_visibility"] = visibility
	case "issue.update":
		desiredDescription, _ := updateDescription(input)
		var metadata editMetadata
		if err := c.ChangeMetadata(ctx, "edit", issue, &metadata); err != nil {
			return nil, err
		}
		field, ok := metadata.Fields["description"]
		if !ok || !hasOperation(field.Operations, "set") || field.Schema.Type != "string" || desiredDescription == nil && field.Required {
			return nil, domain.Failure("PRECONDITION_FAILED", "description is not editable with the set operation", 7)
		}
		if current.Fields.Description == nil {
			return nil, domain.Failure("TRANSPORT_FAILED", "Jira omitted the requested description", 8)
		}
		var description any
		if err := json.Unmarshal(current.Fields.Description, &description); err != nil {
			return nil, domain.Failure("TRANSPORT_FAILED", "Jira returned an invalid description", 8)
		}
		if description != nil {
			if _, ok := description.(string); !ok {
				return nil, domain.Failure("TRANSPORT_FAILED", "Jira returned an unsupported description representation", 8)
			}
		}
		observed["description"] = description
	case "issue.transition":
		transitionID, fields, handoff, err := transitionInput(input)
		if err != nil {
			return nil, err
		}
		var metadata transitionMetadata
		if err := c.ChangeMetadata(ctx, "transitions", issue, &metadata); err != nil {
			return nil, err
		}
		seenTransitionIDs := make(map[string]struct{}, len(metadata.Transitions))
		for _, transition := range metadata.Transitions {
			if transition.ID == "" {
				return nil, domain.Failure("PRECONDITION_FAILED", "transition metadata contains an empty id", 7)
			}
			if _, exists := seenTransitionIDs[transition.ID]; exists {
				return nil, domain.Failure("PRECONDITION_FAILED", "transition metadata contains duplicate ids", 7)
			}
			seenTransitionIDs[transition.ID] = struct{}{}
		}
		var selected *transitionOption
		for i := range metadata.Transitions {
			if metadata.Transitions[i].ID == transitionID {
				selected = &metadata.Transitions[i]
			}
		}
		if current.Fields.Status.ID == "" || current.Fields.Status.Name == "" || selected == nil || selected.To.ID == "" || selected.To.Name == "" || selected.Name == "" || selected.Fields == nil {
			return nil, domain.Failure("PRECONDITION_FAILED", "transition is unavailable or incomplete", 7)
		}
		if err := validateTransitionFields(fields, selected.Fields); err != nil {
			return nil, err
		}
		observed["from_status_id"] = current.Fields.Status.ID
		observed["from_status_name"] = current.Fields.Status.Name
		observed["to_status_id"] = selected.To.ID
		observed["to_status_name"] = selected.To.Name
		observed["transition_name"] = selected.Name
		if handoff != nil {
			comment, err := c.readComment(ctx, issue, handoff.commentID)
			if err != nil {
				return nil, err
			}
			if !hasExactLine(comment.Body, "Стенд: "+handoff.environment) ||
				!hasExactLine(comment.Body, "Версия: "+handoff.version) ||
				!hasExactLine(comment.Body, "Выкладка: "+handoff.deploymentURL) {
				return nil, domain.Failure("PRECONDITION_FAILED", "handoff comment does not contain the exact deployment evidence", 7)
			}
			observed["comment_id"] = comment.ID
			observed["comment_body"] = comment.Body
			observed["comment_visibility"] = comment.Visibility
		}
	default:
		return nil, domain.Failure("UNSUPPORTED_CAPABILITY", "write operation is not allowlisted", 6)
	}
	return observed, nil
}

func (c *Client) readComment(ctx context.Context, issue, commentID string) (jiraComment, error) {
	if !safeIdentifier(issue) || !safeIdentifier(commentID) {
		return jiraComment{}, domain.Failure("INVALID_ARGUMENT", "comment target is invalid", 2)
	}
	var out jiraComment
	if err := c.readRoute(ctx, stdhttp.MethodGet, "/rest/api/2/issue/"+issue+"/comment/"+commentID, nil, nil, &out); err != nil {
		return jiraComment{}, err
	}
	if out.ID == "" || out.ID != commentID {
		return jiraComment{}, domain.Failure("PRECONDITION_FAILED", "handoff comment identity does not match", 7)
	}
	if out.Visibility != nil {
		if err := validateVisibility(out.Visibility); err != nil {
			return jiraComment{}, err
		}
	}
	return out, nil
}

func (c *Client) validateRequestedVisibility(ctx context.Context, projectID string, visibility map[string]any) error {
	if visibility == nil {
		return nil
	}
	if err := validateVisibility(visibility); err != nil {
		return err
	}
	kind := visibility["type"].(string)
	name := visibility["value"].(string)
	switch kind {
	case "group":
		var result map[string]json.RawMessage
		query := url.Values{"groupname": {name}, "includeInactiveUsers": {"false"}, "maxResults": {"1"}, "startAt": {"0"}}
		if err := c.Read(ctx, "group_members", "", query, nil, &result); err != nil {
			return domain.Failure("PRECONDITION_FAILED", "comment visibility group could not be verified", 7)
		}
		var members []json.RawMessage
		values, present := result["values"]
		if !present || string(values) == "null" || json.Unmarshal(values, &members) != nil {
			return domain.Failure("PRECONDITION_FAILED", "comment visibility group response is incomplete", 7)
		}
		return nil
	case "role":
		var roles map[string]string
		if err := c.Read(ctx, "project_roles", projectID, nil, nil, &roles); err != nil {
			return domain.Failure("PRECONDITION_FAILED", "comment visibility role could not be verified", 7)
		}
		roleURL, exists := roles[name]
		if !exists || roleURL == "" {
			return domain.Failure("PRECONDITION_FAILED", "comment visibility role is not available for the project", 7)
		}
		return nil
	default:
		return domain.Failure("PRECONDITION_FAILED", "comment visibility is unsupported", 7)
	}
}

// SendChange dispatches exactly one guarded write request. Transport and
// ambiguous upstream failures are never retried.
func (c *Client) SendChange(ctx context.Context, op, issueID string, input map[string]any) (map[string]any, error) {
	if c == nil || c.base == nil || c.client == nil {
		return nil, domain.Failure("PRECONDITION_FAILED", "HTTP client is not configured", 7)
	}
	if !c.writeCapable {
		return nil, domain.Failure("PRECONDITION_FAILED", "HTTP client is not write-capable", 7)
	}
	if !safeIdentifier(issueID) {
		return nil, domain.Failure("INVALID_ARGUMENT", "issue id is invalid", 2)
	}
	inputID, err := inputIssue(input)
	if err != nil {
		return nil, err
	}
	if inputID != issueID {
		return nil, domain.Failure("PRECONDITION_FAILED", "input issue does not match the guarded target", 7)
	}
	method, endpoint, successStatus := "", "/rest/api/2/issue/"+issueID, 0
	var payload any
	switch op {
	case "comment.add":
		if err := validateCommentInput(input); err != nil {
			return nil, err
		}
		method, endpoint, successStatus = stdhttp.MethodPost, endpoint+"/comment", stdhttp.StatusCreated
		payload = map[string]any{"body": input["body"]}
		if visibility, ok := input["visibility"]; ok {
			payload.(map[string]any)["visibility"] = visibility
		}
	case "issue.update":
		description, err := updateDescription(input)
		if err != nil {
			return nil, err
		}
		method, successStatus = stdhttp.MethodPut, stdhttp.StatusNoContent
		payload = map[string]any{"fields": map[string]any{"description": description}}
	case "issue.transition":
		transitionID, fields, _, err := transitionInput(input)
		if err != nil {
			return nil, err
		}
		method, endpoint, successStatus = stdhttp.MethodPost, endpoint+"/transitions", stdhttp.StatusNoContent
		payload = map[string]any{"transition": map[string]any{"id": transitionID}}
		if len(fields) > 0 {
			payload.(map[string]any)["fields"] = fields
		}
	default:
		return nil, domain.Failure("UNSUPPORTED_CAPABILITY", "write operation is not allowlisted", 6)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, domain.Failure("INVALID_ARGUMENT", "write payload is not valid JSON", 2)
	}
	requestURL := *c.base
	requestURL.Path = c.base.Path + endpoint
	bounded := ctx
	cancel := func() {}
	if _, ok := ctx.Deadline(); !ok {
		bounded, cancel = context.WithTimeout(ctx, requestDeadline)
	}
	defer cancel()
	response, err := c.do(bounded, method, requestURL.String(), encoded)
	if err != nil {
		return nil, writeOutcomeUnknown()
	}
	if response.StatusCode != successStatus {
		status := response.StatusCode
		drainAndClose(response.Body)
		if retryableStatus(status) || status >= 500 || status >= 300 && status < 400 {
			return nil, writeOutcomeUnknown()
		}
		return nil, writeStatusError(status)
	}
	if op == "comment.add" {
		if !isJSON(response.Header.Get("Content-Type")) {
			drainAndClose(response.Body)
			return nil, writeOutcomeUnknown()
		}
		var result struct {
			ID string `json:"id"`
		}
		err = decodeBoundedJSON(response.Body, &result)
		response.Body.Close()
		if err != nil || result.ID == "" {
			return nil, writeOutcomeUnknown()
		}
		return map[string]any{"issue_id": issueID, "comment_id": result.ID}, nil
	}
	drainAndClose(response.Body)
	return map[string]any{"issue_id": issueID}, nil
}

func writeOutcomeUnknown() *domain.Error {
	return domain.Failure("WRITE_OUTCOME_UNKNOWN", "write may have reached Jira; reconcile by reading before any further action", 10)
}

func writeStatusError(status int) *domain.Error {
	switch status {
	case stdhttp.StatusBadRequest, stdhttp.StatusUnprocessableEntity:
		return domain.Failure("INVALID_ARGUMENT", "Jira rejected the write payload", 2)
	case stdhttp.StatusUnauthorized:
		return domain.Failure("AUTHENTICATION_FAILED", "Jira authentication failed", 3)
	case stdhttp.StatusForbidden:
		return domain.Failure("FORBIDDEN", "Jira denied the write operation", 4)
	case stdhttp.StatusNotFound:
		return domain.Failure("NOT_FOUND_OR_NOT_VISIBLE", "resource was not found or is not visible", 5)
	case stdhttp.StatusConflict:
		return domain.Failure("PRECONDITION_FAILED", "Jira rejected the current target state", 7)
	default:
		return writeOutcomeUnknown()
	}
}

func inputIssue(input map[string]any) (string, error) {
	issue, ok := input["issue"].(string)
	if !ok || !safeIdentifier(issue) {
		return "", domain.Failure("INVALID_ARGUMENT", "input issue is invalid", 2)
	}
	return issue, nil
}

func validateCommentInput(input map[string]any) error {
	if err := allowKeys(input, "issue", "body", "format", "visibility"); err != nil {
		return err
	}
	body, ok := input["body"].(string)
	if !ok || body == "" {
		return domain.Failure("INVALID_ARGUMENT", "comment body is required", 2)
	}
	// A handoff publishes the deployment URL during the comment step. Catch
	// embedded credentials here, before the subsequent transition is planned.
	for _, line := range strings.Split(body, "\n") {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(line), "Выкладка: "); ok {
			if u, err := url.Parse(raw); err == nil && u.User != nil {
				return domain.Failure("INVALID_ARGUMENT", "deployment link must not contain credentials", 2)
			}
		}
	}
	format, ok := input["format"].(string)
	if !ok || format != "jira-wiki" && format != "plain" {
		return domain.Failure("INVALID_ARGUMENT", "comment format is unsupported", 2)
	}
	if visibility, ok := input["visibility"]; ok {
		value, ok := visibility.(map[string]any)
		if !ok {
			return domain.Failure("INVALID_ARGUMENT", "comment visibility is invalid", 2)
		}
		return validateVisibility(value)
	}
	return nil
}

func validateVisibility(visibility map[string]any) error {
	if err := allowKeys(visibility, "type", "value"); err != nil {
		return err
	}
	kind, kindOK := visibility["type"].(string)
	value, valueOK := visibility["value"].(string)
	if !kindOK || (kind != "group" && kind != "role") || !valueOK || strings.TrimSpace(value) == "" {
		return domain.Failure("PRECONDITION_FAILED", "comment visibility is unsupported or incomplete", 7)
	}
	return nil
}

func updateDescription(input map[string]any) (any, error) {
	if err := allowKeys(input, "issue", "fields"); err != nil {
		return nil, err
	}
	fields, ok := input["fields"].(map[string]any)
	if !ok || len(fields) != 1 {
		return nil, domain.Failure("INVALID_ARGUMENT", "update must contain only description", 2)
	}
	description, present := fields["description"]
	if !present {
		return nil, domain.Failure("INVALID_ARGUMENT", "description is required", 2)
	}
	if description != nil {
		if _, ok := description.(string); !ok {
			return nil, domain.Failure("INVALID_ARGUMENT", "description must be a string or null", 2)
		}
	}
	return description, nil
}

type handoffInput struct{ commentID, environment, version, deploymentURL string }

var mergeRequestProjectPath = regexp.MustCompile(`^(/[a-zA-Z0-9_.-]+){2,}$`)
var mergeRequestIID = regexp.MustCompile(`^[1-9][0-9]*$`)

// Check the shape of a GitLab web_url without opening it. The agent confirms
// that the MR was created for this issue before requesting the transition.
func validMergeRequestURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") {
		return false
	}
	directory, iid := path.Split(strings.TrimSuffix(u.EscapedPath(), "/"))
	project, ok := strings.CutSuffix(directory, "/merge_requests/")
	project = strings.TrimSuffix(project, "/-")
	return ok && path.Clean(project) == project && mergeRequestProjectPath.MatchString(project) && mergeRequestIID.MatchString(iid)
}

func transitionInput(input map[string]any) (string, map[string]any, *handoffInput, error) {
	if err := allowKeys(input, "issue", "transition_id", "fields", "handoff", "merge_request_url"); err != nil {
		return "", nil, nil, err
	}
	transitionID, ok := input["transition_id"].(string)
	if !ok || !safeIdentifier(transitionID) {
		return "", nil, nil, domain.Failure("INVALID_ARGUMENT", "transition_id is invalid", 2)
	}
	if raw, exists := input["merge_request_url"]; exists {
		mr, ok := raw.(string)
		if !ok || !validMergeRequestURL(mr) {
			return "", nil, nil, domain.Failure("INVALID_ARGUMENT", "merge_request_url must be a direct HTTPS GitLab merge request URL without credentials, query or fragment", 2)
		}
	}
	fields := map[string]any{}
	if raw, ok := input["fields"]; ok {
		fields, ok = raw.(map[string]any)
		if !ok {
			return "", nil, nil, domain.Failure("INVALID_ARGUMENT", "transition fields are invalid", 2)
		}
	}
	var handoff *handoffInput
	if raw, ok := input["handoff"]; ok {
		values, ok := raw.(map[string]any)
		if !ok || allowKeys(values, "comment_id", "comment_plan_ref", "environment", "version", "deployment_url") != nil {
			return "", nil, nil, domain.Failure("INVALID_ARGUMENT", "handoff evidence is invalid", 2)
		}
		read := func(key string) (string, bool) { value, ok := values[key].(string); return value, ok && value != "" }
		commentID, a := read("comment_id")
		commentPlanRef, c := read("comment_plan_ref")
		environment, b := read("environment")
		version, d := read("version")
		deploymentURL, e := read("deployment_url")
		parsed, parseErr := url.Parse(deploymentURL)
		if !a || !b || !c || !d || !e || !safeIdentifier(commentID) || !safeIdentifier(commentPlanRef) || parseErr != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
			return "", nil, nil, domain.Failure("INVALID_ARGUMENT", "handoff evidence is invalid", 2)
		}
		handoff = &handoffInput{commentID, environment, version, deploymentURL}
	}
	return transitionID, fields, handoff, nil
}

func validateTransitionFields(values map[string]any, metadata map[string]fieldMetadata) error {
	for id, meta := range metadata {
		value, supplied := values[id]
		if meta.Required && !supplied {
			return domain.Failure("PRECONDITION_FAILED", "a required transition field is missing", 7)
		}
		if supplied {
			if !meta.Required || !hasOperation(meta.Operations, "set") || !valueMatchesSchema(value, meta.Schema) || !valueAllowed(value, meta.AllowedValues) {
				return domain.Failure("PRECONDITION_FAILED", "transition field value is not permitted by metadata", 7)
			}
		}
	}
	for id := range values {
		if _, ok := metadata[id]; !ok {
			return domain.Failure("PRECONDITION_FAILED", "transition field is not present on the transition screen", 7)
		}
	}
	return nil
}

func hasOperation(operations []string, wanted string) bool {
	for _, operation := range operations {
		if operation == wanted {
			return true
		}
	}
	return false
}

func valueMatchesSchema(value any, schema fieldSchema) bool {
	if value == nil {
		return false
	}
	switch schema.Type {
	case "", "any":
		return false
	case "string", "date", "datetime":
		text, ok := value.(string)
		return ok && strings.TrimSpace(text) != ""
	case "number":
		switch number := value.(type) {
		case float64:
			return !math.IsNaN(number) && !math.IsInf(number, 0)
		case float32:
			return !math.IsNaN(float64(number)) && !math.IsInf(float64(number), 0)
		case int, int32, int64:
			return true
		case json.Number:
			parsed, err := number.Float64()
			return err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0)
		}
		return false
	case "integer":
		switch number := value.(type) {
		case int, int32, int64:
			return true
		case json.Number:
			_, err := number.Int64()
			return err == nil
		case float64:
			return !math.IsNaN(number) && !math.IsInf(number, 0) && number == float64(int64(number))
		}
		return false
	case "array":
		items, ok := value.([]any)
		if !ok || len(items) == 0 {
			return false
		}
		for _, item := range items {
			if !valueMatchesSchema(item, fieldSchema{Type: schema.Items}) {
				return false
			}
		}
		return true
	case "option", "user", "project", "version", "component", "issuelink", "resolution":
		object, ok := value.(map[string]any)
		if !ok || len(object) != 1 {
			return false
		}
		id, ok := object["id"].(string)
		return ok && safeIdentifier(id)
	default:
		return false
	}
}

func valueAllowed(value any, allowed []any) bool {
	if allowed == nil {
		return true
	}
	if len(allowed) == 0 {
		return false
	}
	if values, ok := value.([]any); ok {
		for _, item := range values {
			if !valueAllowed(item, allowed) {
				return false
			}
		}
		return true
	}
	for _, candidate := range allowed {
		if reflect.DeepEqual(value, candidate) {
			return true
		}
		if object, ok := value.(map[string]any); ok {
			candidateObject, ok := candidate.(map[string]any)
			if !ok {
				continue
			}
			wanted, exists := object["id"]
			if exists && reflect.DeepEqual(wanted, candidateObject["id"]) {
				return true
			}
		}
	}
	return false
}

func allowKeys(values map[string]any, allowed ...string) error {
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	for key := range values {
		if _, ok := set[key]; !ok {
			return domain.Failure("INVALID_ARGUMENT", "input contains an unsupported property", 2)
		}
	}
	return nil
}

func isJSON(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.Contains(contentType, "application/json") || strings.Contains(contentType, "+json")
}

func hasExactLine(body, wanted string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSuffix(line, "\r") == wanted {
			return true
		}
	}
	return false
}
