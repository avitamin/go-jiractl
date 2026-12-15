package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"

	jirahttp "github.com/avitamin/go-jiractl/internal/adapters/http"
	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/application/change"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/spf13/cobra"
)

func (i *invocation) changeService() (*change.Service, error) {
	profile, err := config.Resolve(i.v, false)
	if err != nil {
		return nil, err
	}
	if profile.Deployment != "server_dc" {
		return nil, domain.Failure("UNSUPPORTED_CAPABILITY", "changes require a Jira Server/DC profile", 6)
	}
	st, err := i.localStore()
	if err != nil {
		return nil, err
	}
	return change.New(st, profile), nil
}

func changeInput(path string, stdin io.Reader) ([]byte, error) {
	reader := stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return nil, domain.Failure("VALIDATION_FAILED", "change input file is unavailable", 2)
		}
		defer file.Close()
		reader = file
	}
	b, err := io.ReadAll(io.LimitReader(reader, change.MaxInput+1))
	if err != nil || len(b) > change.MaxInput {
		return nil, domain.Failure("VALIDATION_FAILED", "change input exceeds 1 MiB or could not be read", 2)
	}
	return b, nil
}

func (i *invocation) registerChanges() {
	group := &cobra.Command{Use: "change", Short: "Plan and apply one policy-authorized Jira change"}
	plan := &cobra.Command{Use: "plan (--operation OP --input PATH|- | --resume PLAN_REF)", Short: "Read Jira and save an immutable plan with the policy's expiry", Args: cobra.NoArgs}
	plan.Long = "Read Jira and save an immutable plan with the policy's expiry. " +
		"For QA, verify the deployed release and include handoff.comment in the transition input. For a code-review transition include merge_request_url from the MR confirmed by the agent in GitLab. " +
		"A take_work policy rule may derive assignment to the current Jira user; do not pass fields.assignee for that rule. " +
		"Use metadata transitions KEY for the current transition ID and required Jira fields."
	var op, path, resume string
	plan.Flags().StringVar(&op, "operation", "", "comment.add, issue.update (summary and/or description), or issue.transition")
	plan.Flags().StringVar(&path, "input", "", "JSON input file or - for stdin (up to 1 MiB)")
	plan.Flags().StringVar(&resume, "resume", "", "Re-sign only the unsent QA transition after expiry, reusing the recorded comment ID")
	plan.MarkFlagsMutuallyExclusive("resume", "operation")
	plan.MarkFlagsMutuallyExclusive("resume", "input")
	plan.MarkFlagsRequiredTogether("operation", "input")
	plan.MarkFlagsOneRequired("operation", "resume")
	plan.RunE = i.handler("change.plan", func(ctx context.Context, cmd *cobra.Command, _ []string) (domain.Response, error) {
		svc, err := i.changeService()
		if err != nil {
			return domain.Response{}, err
		}
		var p change.Plan
		if cmd.Flags().Changed("resume") {
			p, err = svc.Resume(ctx, resume)
		} else {
			b, readErr := changeInput(path, cmd.InOrStdin())
			if readErr != nil {
				return domain.Response{}, readErr
			}
			p, err = svc.Plan(ctx, op, b)
		}
		if err != nil {
			return domain.Response{}, err
		}
		i.ns = domain.Namespace{Kind: "jira", Profile: p.Payload.Profile, BaseURL: p.Payload.BaseURL, Principal: p.Payload.Principal, SchemaVersion: domain.SchemaVersion}
		return domain.Success("change.plan", p.Payload.Profile, "jira", p), nil
	})
	group.AddCommand(plan)
	for _, action := range []struct{ name, short string }{
		{"show", "Read the saved plan and its local state"},
		{"approve", "Sign a medium-risk plan in your terminal; trusted v2 low needs no approval"},
		{"apply", "Send each authorized step once, or return the saved receipt"},
		{"reconcile", "Read Jira evidence without writing. For QA, matches requires the target status and one newly observed matching comment"},
	} {
		id := "change." + action.name
		cmd := &cobra.Command{Use: action.name + " PLAN_REF", Short: action.short, Args: cobra.ExactArgs(1)}
		cmd.RunE = i.handler(id, func(ctx context.Context, _ *cobra.Command, args []string) (domain.Response, error) {
			svc, err := i.changeService()
			if err != nil {
				return domain.Response{}, err
			}
			// Spilled Jira-derived data, including offline previews, stays in the
			// namespace of the stored plan.
			ns, err := svc.Namespace(ctx, args[0])
			if err != nil {
				return domain.Response{}, err
			}
			i.ns = ns
			var data any
			switch action.name {
			case "show":
				data, err = svc.Show(ctx, args[0])
			case "approve":
				data, err = svc.Approve(ctx, args[0])
			case "apply":
				data, err = svc.Apply(ctx, args[0])
			case "reconcile":
				evidence, err := svc.Reconcile(ctx, args[0])
				if err != nil {
					return domain.Response{}, err
				}
				return reconcileResponse(id, ns.Profile, evidence), nil
			}
			if err != nil {
				return domain.Response{}, err
			}
			return domain.Success(id, ns.Profile, "local", data), nil
		})
		group.AddCommand(cmd)
	}
	i.root.AddCommand(group)
}

func reconcileResponse(command, profile string, data map[string]any) domain.Response {
	r := domain.Success(command, profile, "jira", data)
	if reconcileIncomplete(data) {
		r.Status = "partial"
		r.Meta.Complete = false
		r.Error = domain.Failure("PARTIAL_RESULT", "Jira reconciliation is incomplete", 9)
	}
	return r
}

func reconcileIncomplete(evidence map[string]any) bool {
	if _, failed := evidence["status_read_error"]; failed {
		return true
	}
	if _, failed := evidence["assignee_read_error"]; failed {
		return true
	}
	if complete, reported := evidence["complete"].(bool); reported && !complete {
		return true
	}
	switch evidence["comment_observation"] {
	case "read_unavailable", "incomplete_baseline", "incomplete_read":
		return true
	case "no_baseline":
		// A handoff transition requires the pre-send baseline to distinguish
		// the comment sent by this plan. Successful status observation marks
		// this as a compound transition rather than standalone comment.add.
		_, compound := evidence["observed_status_id"]
		return compound
	default:
		return false
	}
}

func (i *invocation) registerMetadata() {
	group := &cobra.Command{Use: "metadata", Short: "Read edit and transition metadata for one Jira issue"}
	for _, kind := range []string{"edit", "transitions"} {
		id := "metadata." + kind
		cmd := &cobra.Command{Use: kind + " KEY_OR_ID", Short: "Read available " + kind + " metadata", Args: cobra.ExactArgs(1)}
		cmd.RunE = i.handler(id, func(ctx context.Context, _ *cobra.Command, args []string) (domain.Response, error) {
			profile, err := config.Resolve(i.v, true)
			if err != nil {
				return domain.Response{}, err
			}
			client, err := jirahttp.New(profile)
			if err != nil {
				return domain.Response{}, err
			}
			// Identity is required for spilling Jira metadata to private storage.
			session := application.Session{Client: client, Namespace: domain.Namespace{Kind: "jira", Profile: profile.Name, BaseURL: profile.BaseURL, SchemaVersion: domain.SchemaVersion}}
			if err := session.Identity(ctx); err != nil {
				return domain.Response{}, err
			}
			i.ns = session.Namespace
			var issue struct {
				ID     string
				Key    string
				Fields struct {
					Project struct{ ID string }
					Status  struct{ ID, Name string }
				}
			}
			if err := client.Read(ctx, "issue", args[0], url.Values{"fields": {"project,status"}}, nil, &issue); err != nil {
				return domain.Response{}, err
			}
			if issue.ID == "" || issue.Key == "" || issue.Fields.Project.ID == "" || issue.Fields.Status.ID == "" {
				return domain.Response{}, domain.Failure("PRECONDITION_FAILED", "metadata target identity is incomplete", 7)
			}
			// Discovery preserves field names, allowed values and null/absent exactly
			// as Jira returned them. Planning validates its own typed projection.
			var data map[string]json.RawMessage
			if err := client.ChangeMetadata(ctx, kind, issue.ID, &data); err != nil {
				return domain.Response{}, err
			}
			return domain.Success(id, profile.Name, "jira", map[string]any{
				"issue_id": issue.ID, "issue_key": issue.Key, "project_id": issue.Fields.Project.ID,
				"from_status_id": issue.Fields.Status.ID, "from_status_name": issue.Fields.Status.Name, "metadata": data,
			}), nil
		})
		group.AddCommand(cmd)
	}
	i.root.AddCommand(group)
}
