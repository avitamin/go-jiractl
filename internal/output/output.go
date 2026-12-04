// Package output produces bounded response envelopes without writing stdout.
package output

import (
	"context"
	"encoding/json"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

func Encode(ctx context.Context, r domain.Response, budget int, ns domain.Namespace, s *store.Store, artifactHint func(string, any) string) ([]byte, error) {
	full, err := marshalLine(r)
	if err != nil {
		return nil, domain.Failure("INTERNAL_ERROR", "response encoding failed", 70)
	}
	if budget >= 0 && len(full) <= budget {
		return full, nil
	}
	if budget < 0 {
		return nil, domain.Failure("PRECONDITION_FAILED", "output budget is invalid", 7)
	}
	if r.Status == "error" || r.Data == nil {
		return nil, domain.Failure("PRECONDITION_FAILED", "output budget is too small", 7)
	}
	if ns.Kind == "jira" && ns.Principal == "" {
		return nil, domain.Failure("PRECONDITION_FAILED", "Jira principal is required", 7)
	}
	if s == nil {
		return nil, domain.Failure("STORAGE_ERROR", "artifact store is unavailable", 11)
	}
	selectedData := r.Data
	data, err := json.Marshal(selectedData)
	if err != nil {
		return nil, domain.Failure("INTERNAL_ERROR", "response data encoding failed", 70)
	}
	// Check the descriptor-sized envelope before publishing any data.
	probe := r
	probe.Data = nil
	probe.Artifact = &domain.Artifact{Ref: "a_00000000000000000000000000000000", Kind: "json", Bytes: int64(len(data)), SHA256: "0000000000000000000000000000000000000000000000000000000000000000"}
	probe.Meta.Delivery = "artifact"
	if artifactHint != nil {
		probe.Meta.Hint = artifactHint(probe.Artifact.Ref, selectedData)
	}
	boundedProbe, err := marshalLine(probe)
	if err != nil || len(boundedProbe) > budget {
		return nil, domain.Failure("PRECONDITION_FAILED", "response metadata exceeds output budget", 7)
	}
	artifact, err := s.Put(ctx, ns, data, r.Meta)
	if err != nil {
		return nil, err
	}
	r.Data = nil
	r.Artifact = &artifact
	r.Meta.Delivery = "artifact"
	if artifactHint != nil {
		r.Meta.Hint = artifactHint(artifact.Ref, selectedData)
	}
	spilled, err := marshalLine(r)
	if err != nil {
		return nil, domain.Failure("INTERNAL_ERROR", "response encoding failed", 70)
	}
	if len(spilled) > budget {
		return nil, domain.Failure("PRECONDITION_FAILED", "output budget is too small", 7)
	}
	return spilled, nil
}

func marshalLine(value any) ([]byte, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
