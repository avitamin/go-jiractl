package http

import "github.com/avitamin/go-jiractl/internal/domain"

func validateInlineHandoffComment(body, format string, visibility map[string]any) error {
	if body == "" || format != "jira-wiki" && format != "plain" {
		return domain.Failure("INVALID_ARGUMENT", "inline handoff comment is invalid", 2)
	}
	if visibility != nil && validateVisibility(visibility) != nil {
		return domain.Failure("INVALID_ARGUMENT", "inline handoff comment visibility is invalid", 2)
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
