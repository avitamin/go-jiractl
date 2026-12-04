package cli

import (
	"context"
	"strings"

	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/spf13/cobra"
)

func (i *invocation) offline() (*application.Session, error) {
	ns := i.offlineNamespace()
	s, err := i.localStore()
	if err != nil {
		return nil, err
	}
	i.session = &application.Session{Store: s, Namespace: ns}
	return i.session, nil
}

func (i *invocation) registerSnapshots() {
	root := &cobra.Command{Use: "snapshot", Short: "Create, inspect, and compare snapshots"}
	create := &cobra.Command{Use: "create", Args: cobra.NoArgs}
	projectionFlags(create)
	create.Flags().String("jql-file", "", "UTF-8 query file")
	create.Flags().String("keys-file", "", "One issue key/ID per line")
	create.MarkFlagsMutuallyExclusive("jql-file", "keys-file")
	create.Flags().Int("max-issues", 0, "Capture limit (1..10000), required for JQL")
	create.Flags().String("sections", "", "comments,links,attachments")
	create.Flags().Int("max-comments-per-issue", 1000, "Comments capture cap")
	create.RunE = i.handler("snapshot.create", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		queryFile, _ := cmd.Flags().GetString("jql-file")
		keysFile, _ := cmd.Flags().GetString("keys-file")
		maxIssues, _ := cmd.Flags().GetInt("max-issues")
		maxComments, _ := cmd.Flags().GetInt("max-comments-per-issue")
		if (queryFile == "") == (keysFile == "") || maxComments < 1 || maxComments > 10000 {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "invalid capture input or comment cap", 2)
		}
		fields, err := projection(cmd)
		if err != nil {
			return domain.Response{}, err
		}
		opts := application.CaptureOptions{MaxIssues: maxIssues, MaxComments: maxComments, Fields: fields}
		if queryFile != "" {
			opts.JQL, err = readText(queryFile)
		} else {
			var text string
			text, err = readText(keysFile)
			seen := map[string]bool{}
			for _, line := range strings.Split(text, "\n") {
				line = strings.TrimSpace(line)
				if line != "" && !seen[line] {
					seen[line] = true
					opts.Keys = append(opts.Keys, line)
				}
			}
			if !cmd.Flags().Changed("max-issues") {
				opts.MaxIssues = len(opts.Keys)
			}
		}
		if err != nil {
			return domain.Response{}, err
		}
		if opts.MaxIssues < 1 || opts.MaxIssues > 10000 {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "max-issues must be between 1 and 10000", 2)
		}
		sections, _ := cmd.Flags().GetString("sections")
		if sections != "" {
			for _, section := range strings.Split(sections, ",") {
				if section != "comments" && section != "links" && section != "attachments" {
					return domain.Response{}, domain.Failure("VALIDATION_FAILED", "invalid capture section", 2)
				}
				opts.Sections = append(opts.Sections, section)
			}
		}
		p, err := config.Resolve(i.v, true)
		if err != nil {
			return domain.Response{}, err
		}
		opts.Concurrency = p.ReadConcurrency
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		return s.Capture(ctx, opts)
	})
	resume := &cobra.Command{Use: "resume RUN_REF", Args: cobra.ExactArgs(1)}
	resume.RunE = i.handler("snapshot.resume", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		return s.Resume(ctx, args[0])
	})
	show := &cobra.Command{Use: "show SNAPSHOT_REF", Args: cobra.ExactArgs(1)}
	show.RunE = i.handler("snapshot.show", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		s, err := i.offline()
		if err != nil {
			return domain.Response{}, err
		}
		return s.Show(ctx, args[0])
	})
	read := &cobra.Command{Use: "read SNAPSHOT_REF", Args: cobra.ExactArgs(1)}
	read.Flags().String("issue", "", "Issue key/ID")
	read.Flags().String("section", "", "Captured section")
	read.Flags().String("fields", "", "Captured normalized fields")
	read.MarkFlagsMutuallyExclusive("section", "fields")
	read.RunE = i.handler("snapshot.read", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		id, _ := cmd.Flags().GetString("issue")
		section, _ := cmd.Flags().GetString("section")
		csv, _ := cmd.Flags().GetString("fields")
		if id == "" {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "issue is required", 2)
		}
		var fields []string
		var err error
		if cmd.Flags().Changed("fields") {
			if csv == "" {
				return domain.Response{}, domain.Failure("VALIDATION_FAILED", "fields must not be empty", 2)
			}
			fields, err = application.Fields("", csv)
			if err != nil {
				return domain.Response{}, err
			}
		}
		s, err := i.offline()
		if err != nil {
			return domain.Response{}, err
		}
		return s.SnapshotRead(ctx, args[0], id, section, fields)
	})
	diff := &cobra.Command{Use: "diff BEFORE AFTER", Args: cobra.ExactArgs(2)}
	diff.Flags().String("fields", "summary,status,assignee,updated", "Fields to compare")
	diff.RunE = i.handler("snapshot.diff", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		csv, _ := cmd.Flags().GetString("fields")
		fields, err := application.Fields("", csv)
		if err != nil {
			return domain.Response{}, err
		}
		s, err := i.offline()
		if err != nil {
			return domain.Response{}, err
		}
		return s.Diff(ctx, args[0], args[1], fields)
	})
	root.AddCommand(create, resume, show, read, diff)
	i.root.AddCommand(root)
}
