package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/testenv"
)

func TestArtifactReadReturnsLargestFittingArrayPrefix(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	const total = 100
	items := make([]map[string]any, total)
	for n := range items {
		items[n] = map[string]any{"id": strconv.Itoa(n), "body": strings.Repeat("x", 140+n%7)}
	}
	ref := artifactTestPut(t, state, domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}, map[string]any{"items": items})

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"--max-bytes", "1024", "artifact", "read", ref, "--pointer", "/items", "--limit", strconv.Itoa(total)}, &stdout, &stderr)
	var response domain.Response
	if code != 0 || json.Unmarshal(stdout.Bytes(), &response) != nil || stderr.Len() != 0 || len(stdout.Bytes()) > 1024 {
		t.Fatalf("exit=%d bytes=%d out=%s stderr=%s", code, len(stdout.Bytes()), stdout.String(), stderr.String())
	}
	delivered, ok := response.Data.([]any)
	if !ok || len(delivered) == 0 || len(delivered) >= total {
		t.Fatalf("unexpected delivered prefix: %T len=%d", response.Data, len(delivered))
	}

	// Reconstruct the exact next candidate envelope. It must exceed the budget;
	// otherwise artifact read did not return the largest fitting prefix.
	next := len(delivered) + 1
	response.Data = append(delivered, items[len(delivered)])
	response.Meta.Pagination.Returned = next
	response.Meta.Continuation["next_offset"] = next
	response.Meta.Hint = fmt.Sprintf("jiractl --max-bytes 1024 artifact read %s --pointer /items --offset %d --limit %d", ref, next, next)
	candidate, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidate)+1 <= 1024 {
		t.Fatalf("next prefix still fits: delivered=%d next_bytes=%d", len(delivered), len(candidate)+1)
	}
}
