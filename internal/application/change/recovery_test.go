package change

import (
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

const recoveryTransitionInput = `{"issue":"APP-1","transition_id":"31","handoff":{"environment":"staging","version":"1.2.3","deployment_url":"https://deploy.example/releases/123","comment":{"body":"Release completed\nСтенд: staging\nВерсия: 1.2.3\nВыкладка: https://deploy.example/releases/123\nChecks passed","format":"plain"}}}`

type recoveryJira struct {
	jira
	read func(context.Context, string, string, url.Values, any, any) error
	send func(context.Context, string, string, map[string]any) (map[string]any, error)
}

func (j *recoveryJira) Read(ctx context.Context, operation, id string, query url.Values, body, out any) error {
	if j.read != nil {
		return j.read(ctx, operation, id, query, body, out)
	}
	return j.jira.Read(ctx, operation, id, query, body, out)
}

func (j *recoveryJira) SendChange(ctx context.Context, operation, id string, input map[string]any) (map[string]any, error) {
	if j.send != nil {
		return j.send(ctx, operation, id, input)
	}
	return j.jira.SendChange(ctx, operation, id, input)
}

type recoveryApplyResult struct {
	receipt json.RawMessage
	err     error
}

func recoveryAuthority(base func() (access, error), wrap func(jira) jira) func() (access, error) {
	return func() (access, error) {
		auth, err := base()
		if err != nil {
			return access{}, err
		}
		client := auth.client
		auth.client = func() (jira, error) {
			j, err := client()
			if err != nil {
				return nil, err
			}
			return wrap(j), nil
		}
		return auth, nil
	}
}

func reopenRecoveryService(t *testing.T, r *flowRig, authority func() (access, error)) (*store.Store, *Service) {
	t.Helper()
	reopened, err := store.Open(r.storeRoot, 16<<20)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	service := New(reopened, r.service.profile)
	service.now = r.service.now
	service.authority = authority
	return reopened, service
}

func awaitRecoverySignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func awaitRecoveryResult(t *testing.T, result <-chan recoveryApplyResult) recoveryApplyResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for apply result")
		return recoveryApplyResult{}
	}
}

func recoveryTransitionPOSTs(r *flowRig) int {
	posts := 0
	for _, request := range r.requestsSince(0) {
		if request.method == "POST" && request.path == "/rest/api/2/issue/10001/transitions" {
			posts++
		}
	}
	return posts
}

func TestRecoveryReserveBeforePOSTIsOutcomeUnknownAfterReopen(t *testing.T) {
	r := newFlowRig(t)
	p := r.planApprove("issue.transition", recoveryTransitionInput)
	baseAuthority := r.service.authority
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.service.authority = recoveryAuthority(baseAuthority, func(next jira) jira {
		return &recoveryJira{jira: next, send: func(context.Context, string, string, map[string]any) (map[string]any, error) {
			once.Do(func() { close(entered) })
			<-release
			return nil, domain.Failure("TRANSPORT_FAILED", "synthetic process stopped before POST", 8)
		}}
	})

	result := make(chan recoveryApplyResult, 1)
	go func() {
		receipt, err := r.service.Apply(context.Background(), p.Ref)
		result <- recoveryApplyResult{receipt, err}
	}()
	awaitRecoverySignal(t, entered, "reserved dispatch")

	reopened, restarted := reopenRecoveryService(t, r, baseAuthority)
	record, err := reopened.Change(context.Background(), p.Ref, "flow")
	if err != nil || record.State != "applying" || len(record.Baseline) == 0 {
		t.Fatalf("reopened record state=%q baseline=%s err=%v", record.State, record.Baseline, err)
	}
	_, err = restarted.Apply(context.Background(), p.Ref)
	requireCode(t, err, "WRITE_OUTCOME_UNKNOWN")
	evidence, err := restarted.Reconcile(context.Background(), p.Ref)
	if err != nil || evidence["state"] != "applying" {
		t.Fatalf("reconcile applying record: evidence=%#v err=%v", evidence, err)
	}
	if writes := r.writeCount("transition"); writes != 0 {
		t.Fatalf("writes before release = %d, want 0", writes)
	}
	if posts := recoveryTransitionPOSTs(r); posts != 0 {
		t.Fatalf("transition POSTs after reconcile = %d, want 0", posts)
	}

	close(release)
	got := awaitRecoveryResult(t, result)
	requireCode(t, got.err, "WRITE_OUTCOME_UNKNOWN")
	if writes := r.writeCount("transition"); writes != 0 {
		t.Fatalf("writes after stopped dispatch = %d, want 0", writes)
	}
}

func TestRecoveryPOSTBeforeReceiptIsNotRepeatedAfterReopen(t *testing.T) {
	r := newFlowRig(t)
	p := r.planApprove("issue.transition", recoveryTransitionInput)
	baseAuthority := r.service.authority
	posted, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.service.authority = recoveryAuthority(baseAuthority, func(next jira) jira {
		return &recoveryJira{jira: next, send: func(ctx context.Context, operation, id string, input map[string]any) (map[string]any, error) {
			_, err := next.SendChange(ctx, operation, id, input)
			if err != nil {
				return nil, err
			}
			once.Do(func() { close(posted) })
			<-release
			return nil, domain.Failure("TRANSPORT_FAILED", "synthetic response loss after POST", 8)
		}}
	})

	result := make(chan recoveryApplyResult, 1)
	go func() {
		receipt, err := r.service.Apply(context.Background(), p.Ref)
		result <- recoveryApplyResult{receipt, err}
	}()
	awaitRecoverySignal(t, posted, "transition POST")

	reopened, restarted := reopenRecoveryService(t, r, baseAuthority)
	record, err := reopened.Change(context.Background(), p.Ref, "flow")
	if err != nil || record.State != "applying" {
		t.Fatalf("reopened record state=%q err=%v", record.State, err)
	}
	_, err = restarted.Apply(context.Background(), p.Ref)
	requireCode(t, err, "WRITE_OUTCOME_UNKNOWN")
	evidence, err := restarted.Reconcile(context.Background(), p.Ref)
	if err != nil || evidence["state"] != "applying" {
		t.Fatalf("reconcile applying record: evidence=%#v err=%v", evidence, err)
	}
	if writes := r.writeCount("transition"); writes != 1 {
		t.Fatalf("transition writes = %d, want 1", writes)
	}
	if posts := recoveryTransitionPOSTs(r); posts != 1 {
		t.Fatalf("transition POSTs after reconcile = %d, want 1", posts)
	}

	close(release)
	got := awaitRecoveryResult(t, result)
	requireCode(t, got.err, "WRITE_OUTCOME_UNKNOWN")
	final, err := reopened.Change(context.Background(), p.Ref, "flow")
	if err != nil || final.State != "outcome_unknown" {
		t.Fatalf("final record state=%q err=%v", final.State, err)
	}
}

func TestRecoverySaved204SurvivesReadFailureAfterReopen(t *testing.T) {
	r := newFlowRig(t)
	p := r.planApprove("issue.transition", recoveryTransitionInput)
	receipt := r.apply(p)
	if result := receipt["result"].(map[string]any); result["status_code"] != float64(204) || result["comment_id_provided"] != false {
		t.Fatalf("saved transition result = %#v", result)
	}
	baseAuthority := r.service.authority
	readFailureAuthority := recoveryAuthority(baseAuthority, func(next jira) jira {
		return &recoveryJira{jira: next, read: func(ctx context.Context, operation, id string, query url.Values, body, out any) error {
			if operation == "issue" && id == "10001" {
				return domain.Failure("TRANSPORT_FAILED", "synthetic GET failure", 8)
			}
			return next.Read(ctx, operation, id, query, body, out)
		}}
	})
	_, restarted := reopenRecoveryService(t, r, readFailureAuthority)

	repeated, err := restarted.Apply(context.Background(), p.Ref)
	if err != nil {
		t.Fatalf("repeat apply: %v", err)
	}
	wantReceipt, _ := json.Marshal(receipt)
	if !reflect.DeepEqual([]byte(repeated), wantReceipt) {
		t.Fatalf("repeat receipt = %s, want %s", repeated, wantReceipt)
	}
	evidence, err := restarted.Reconcile(context.Background(), p.Ref)
	if err != nil {
		t.Fatalf("reconcile after GET failure: %v", err)
	}
	if evidence["state"] != "applied" || evidence["status_read_error"] != "TRANSPORT_FAILED" {
		t.Fatalf("reconcile evidence = %#v", evidence)
	}
	if _, compared := evidence["matches"]; compared {
		t.Fatalf("failed read reported a comparison result: %#v", evidence)
	}
	if _, ok := evidence["receipt"].(json.RawMessage); !ok {
		t.Fatalf("saved receipt missing from evidence: %#v", evidence)
	}
	if writes := r.writeCount("transition"); writes != 1 {
		t.Fatalf("transition writes = %d, want 1", writes)
	}
}

func TestRecoveryTerminalRefusalIsDurableAfterReopen(t *testing.T) {
	r := newFlowRig(t)
	p := r.planApprove("issue.transition", recoveryTransitionInput)
	baseAuthority := r.service.authority
	r.upstream.mu.Lock()
	r.upstream.rejectTransition = true
	r.upstream.mu.Unlock()

	_, err := r.service.Apply(context.Background(), p.Ref)
	requireCode(t, err, "INVALID_ARGUMENT")
	reopened, restarted := reopenRecoveryService(t, r, baseAuthority)
	record, err := reopened.Change(context.Background(), p.Ref, "flow")
	if err != nil || record.State != "failed" {
		t.Fatalf("reopened record state=%q err=%v", record.State, err)
	}
	_, err = restarted.Apply(context.Background(), p.Ref)
	requireCode(t, err, "PRECONDITION_FAILED")
	if posts := recoveryTransitionPOSTs(r); posts != 1 {
		t.Fatalf("transition POSTs = %d, want 1", posts)
	}
	r.upstream.mu.Lock()
	statusID, comments := r.upstream.statusID, len(r.upstream.comments)
	r.upstream.mu.Unlock()
	if statusID != "10" || comments != 0 || r.writeCount("transition") != 0 {
		t.Fatalf("rejected transition changed Jira state: status=%q comments=%d writes=%d", statusID, comments, r.writeCount("transition"))
	}
}

type recoveryBaselineKey struct{}

func TestRecoveryConcurrentApplyKeepsWinningBaselineAfterReopen(t *testing.T) {
	r := newFlowRig(t)
	p := r.planApprove("issue.transition", recoveryTransitionInput)
	baseAuthority := r.service.authority
	baselinesReady, releaseBaselines := make(chan struct{}), make(chan struct{})
	winner := make(chan string, 1)
	var baselineCount int
	var baselineMu sync.Mutex
	var readyOnce sync.Once
	r.service.authority = recoveryAuthority(baseAuthority, func(next jira) jira {
		return &recoveryJira{jira: next,
			read: func(ctx context.Context, operation, id string, query url.Values, body, out any) error {
				name, _ := ctx.Value(recoveryBaselineKey{}).(string)
				if operation != "comments" || name == "" {
					return next.Read(ctx, operation, id, query, body, out)
				}
				baselineMu.Lock()
				baselineCount++
				if baselineCount == 2 {
					readyOnce.Do(func() { close(baselinesReady) })
				}
				baselineMu.Unlock()
				<-releaseBaselines
				raw, _ := json.Marshal(map[string]any{"startAt": 0, "total": 1, "comments": []map[string]any{{"id": "baseline-" + name, "body": "other"}}})
				return json.Unmarshal(raw, out)
			},
			send: func(ctx context.Context, operation, id string, input map[string]any) (map[string]any, error) {
				winner <- ctx.Value(recoveryBaselineKey{}).(string)
				return next.SendChange(ctx, operation, id, input)
			},
		}
	})

	start := make(chan struct{})
	results := make(chan recoveryApplyResult, 2)
	for _, name := range []string{"alpha", "beta"} {
		name := name
		go func() {
			<-start
			ctx := context.WithValue(context.Background(), recoveryBaselineKey{}, name)
			receipt, err := r.service.Apply(ctx, p.Ref)
			results <- recoveryApplyResult{receipt, err}
		}()
	}
	close(start)
	awaitRecoverySignal(t, baselinesReady, "both baseline scans")
	close(releaseBaselines)
	first, second := awaitRecoveryResult(t, results), awaitRecoveryResult(t, results)
	successes, unknown := 0, 0
	for _, got := range []recoveryApplyResult{first, second} {
		switch {
		case got.err == nil:
			successes++
		case domain.AsError(got.err).Code == "WRITE_OUTCOME_UNKNOWN":
			unknown++
		default:
			t.Fatalf("concurrent apply error: %v", got.err)
		}
	}
	if successes < 1 || successes+unknown != 2 {
		t.Fatalf("concurrent results success=%d unknown=%d", successes, unknown)
	}
	winnerName := <-winner
	reopened, _ := reopenRecoveryService(t, r, baseAuthority)
	record, err := reopened.Change(context.Background(), p.Ref, "flow")
	if err != nil || record.State != "applied" {
		t.Fatalf("reopened record state=%q err=%v", record.State, err)
	}
	var baseline commentBaseline
	if err := json.Unmarshal(record.Baseline, &baseline); err != nil {
		t.Fatalf("decode baseline %s: %v", record.Baseline, err)
	}
	wantIDs := []string{"baseline-" + winnerName}
	if !baseline.Complete || !reflect.DeepEqual(baseline.IDs, wantIDs) {
		t.Fatalf("saved baseline = %#v, winner = %q", baseline, winnerName)
	}
	if writes := r.writeCount("transition"); writes != 1 {
		t.Fatalf("transition writes = %d, want 1", writes)
	}
}
