package http

import (
	"net/url"
	"strings"

	"github.com/avitamin/go-jiractl/internal/domain"
)

func validateInlineHandoffComment(body, format string, visibility map[string]any) error {
	if body == "" || format != "jira-wiki" && format != "plain" {
		return domain.Failure("INVALID_ARGUMENT", "inline handoff comment is invalid", 2)
	}
	if err := validateDeploymentLinks(body); err != nil {
		return err
	}
	if visibility != nil && validateVisibility(visibility) != nil {
		return domain.Failure("INVALID_ARGUMENT", "inline handoff comment visibility is invalid", 2)
	}
	return nil
}

func validateDeploymentLinks(body string) error {
	for _, line := range strings.Split(body, "\n") {
		value, isDeploymentLine := strings.CutPrefix(strings.TrimSpace(line), "Выкладка:")
		if !isDeploymentLine {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(value))
		if err == nil && parsed.User != nil {
			return domain.Failure("INVALID_ARGUMENT", "deployment link must not contain credentials", 2)
		}
	}
	return nil
}

func validateHandoffLines(handoff *handoffInput) error {
	if handoff == nil || !handoff.inline {
		return nil
	}
	if !hasExactLine(handoff.body, "Стенд: "+handoff.environment) ||
		!hasExactLine(handoff.body, "Версия: "+handoff.version) ||
		!hasExactLine(handoff.body, "Выкладка: "+handoff.deploymentURL) {
		return domain.Failure("PRECONDITION_FAILED", "handoff comment does not contain the exact deployment evidence", 7)
	}
	return nil
}

func inlineCommentUpdate(handoff *handoffInput) map[string]any {
	comment := map[string]any{"body": handoff.body}
	if handoff.visibility != nil {
		comment["visibility"] = handoff.visibility
	}
	return map[string]any{"comment": []any{map[string]any{"add": comment}}}
}
